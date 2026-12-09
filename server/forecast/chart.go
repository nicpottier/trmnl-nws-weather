package forecast

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GridData is the subset of /gridpoints/{wfo}/{x},{y} the chart needs. Every series is a list
// of values over ISO 8601 intervals ("2026-10-25T12:00:00+00:00/PT6H"), in metric units.
type GridData struct {
	Properties struct {
		Elevation                 Quantity      `json:"elevation"`
		Temperature               GridSeries    `json:"temperature"`
		SnowfallAmount            GridSeries    `json:"snowfallAmount"`
		QuantitativePrecipitation GridSeries    `json:"quantitativePrecipitation"`
		WindGust                  GridSeries    `json:"windGust"` // km/h
		SkyCover                  GridSeries    `json:"skyCover"` // percent
		Weather                   WeatherSeries `json:"weather"`
	} `json:"properties"`

	pastFog fogIntervals // fog saved from earlier forecasts, for hours before this one starts (skyhistory.go)
}

type GridSeries struct {
	Values []struct {
		ValidTime string   `json:"validTime"`
		Value     *float64 `json:"value"`
	} `json:"values"`
}

func (c *nwsClient) GridData(ctx context.Context, url string) (*GridData, error) {
	g := &GridData{}
	if err := c.get(ctx, url, g); err != nil {
		return nil, err
	}
	return g, nil
}

var durationRE = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?)?$`)

// parseInterval parses "2026-10-25T12:00:00+00:00/PT6H" (NWS only uses days, hours and minutes).
func parseInterval(s string) (time.Time, time.Time, error) {
	startS, durS, ok := strings.Cut(s, "/")
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("bad interval %q", s)
	}
	start, err := time.Parse(time.RFC3339, startS)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	m := durationRE.FindStringSubmatch(durS)
	if m == nil {
		return time.Time{}, time.Time{}, fmt.Errorf("bad duration %q", durS)
	}
	var d time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if m[i+1] != "" {
			n, _ := strconv.Atoi(m[i+1])
			d += time.Duration(n) * unit
		}
	}
	return start, start.Add(d), nil
}

type interval struct {
	start, end time.Time
	value      float64
}

func (s GridSeries) intervals() []interval {
	out := []interval{}
	for _, v := range s.Values {
		if v.Value == nil {
			continue
		}
		start, end, err := parseInterval(v.ValidTime)
		if err != nil {
			continue
		}
		out = append(out, interval{start, end, *v.Value})
	}
	return out
}

// amountBetween sums an accumulation series over [from, to), splitting intervals proportionally.
func amountBetween(ivs []interval, from, to time.Time) float64 {
	total := 0.0
	for _, iv := range ivs {
		lo, hi := maxTime(iv.start, from), minTime(iv.end, to)
		if !hi.After(lo) {
			continue
		}
		total += iv.value * float64(hi.Sub(lo)) / float64(iv.end.Sub(iv.start))
	}
	return total
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Chart is drawn in two layers: an SVG temperature line in a 1000x100 viewBox stretched over the
// chart area, and HTML bars (so the Framework can dither their shading on 1-bit screens).
type Chart struct {
	TempPath  string    `json:"temp_path"`  // SVG path, viewBox 0 0 1000 100
	FreezeY   *float64  `json:"freeze_y"`   // y of 32°F / 0°C in the viewBox, if in range
	NowX      float64   `json:"now_x"`      // x of the current time, 0-1000
	NowPct    float64   `json:"now_pct"`    // the same, as a percentage
	NowY      *float64  `json:"now_y"`      // y of the temperature line at now_x (0-100), if known
	TempMax   int       `json:"temp_max"`   // temperature at the top of the chart
	TempMin   int       `json:"temp_min"`   // temperature at the bottom
	BarKind   string    `json:"bar_kind"`   // "auto", "snow" or "precip"
	Bars      []Bar     `json:"bars"`       // one per 6 hours
	Storms    []Storm   `json:"storms"`     // snow/rain totals per storm, centered under it
	Gusts     []Storm   `json:"gusts"`      // peak gust per windy spell, centered under it
	Marks     []Mark    `json:"marks"`      // suns and gust labels for the top band, left to right
	Suns      []float64 `json:"suns"`       // where a sun peeks out over a clear, sunny stretch: x, 0-100 %
	RainPath  string    `json:"rain_path"`  // rain falling from the clouds: SVG path over the whole plot, viewBox 0 0 1000 100
	SnowPath  string    `json:"snow_path"`  // the same for snow
	CloudPath string    `json:"cloud_path"` // sky cover alone, without fog (mockup)
	CloudEdge string    `json:"cloud_edge"`
	FogPath   string    `json:"fog_path"` // fog alone, as cover (mockup)
	FogEdge   string    `json:"fog_edge"`
	WindLine  string    `json:"wind_line"`    // gusts as a curve hanging from the top: SVG path, viewBox 0 0 1000 100 over the wind band
	HasAmount bool      `json:"has_amount"`   // any snow/rain at all in the window
	Days      int       `json:"days"`         // columns in the chart
	Snow      float64   `json:"snow_total"`   // total snowfall over the window, display units
	Rain      float64   `json:"rain_total"`   // total rain (or all precip, in "precip" mode)
	Label     string    `json:"label"`        // e.g. "Snow 1.8″ · Rain 0.25″"
	Freeze    string    `json:"freeze_label"` // "32°" or "0°"

	samples  []sample  // hourly temperatures in display units, kept so the scale can be changed
	skyHours []skyHour // smoothed cloud cover per hour from now on (see fillSky)
	start    time.Time // the chart's first hour
	end      time.Time // and the end of its last
	freeze   float64   // 32 or 0, in display units

	// Snow and rain still forecast for the rest of today (the current 6-hour block included),
	// and the amounts below which they count as flurries / sprinkles, all in display units.
	restSnow, restRain  float64
	flurries, sprinkles float64
}

type sample struct {
	x, t     float64 // x in the 0-1000 viewBox, temperature in display units
	forecast bool    // from the NWS forecast rather than a station reading
}

const barHours = 6

// buildChart lays out days*24 hours starting at local midnight `back` days before today, and
// fills each Day's snow/precip totals. barMode is "auto", "snow" or "precip". With station
// data, hours already past are drawn from obs (temperatures) and seen (snow and rain).
func buildChart(grid *GridData, days []Day, loc *time.Location, now time.Time, units, barMode string,
	obs *stationSeries, seen *observed, back int) *Chart {
	n := len(days)
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	start := today.AddDate(0, 0, -back)
	end := start.AddDate(0, 0, n)
	span := float64(end.Sub(start))
	xOf := func(t time.Time) float64 { return float64(t.Sub(start)) / span * 1000 }

	c := &Chart{Days: n, Freeze: "32°", start: start, end: end}
	c.NowX = math.Round(xOf(now)*10) / 10
	c.NowPct = c.NowX / 10

	// Hourly temperature samples, converted to display units.
	for _, iv := range grid.Properties.Temperature.intervals() {
		for t := iv.start; t.Before(iv.end); t = t.Add(time.Hour) {
			if t.Before(start) || !t.Before(end) {
				continue
			}
			temp := iv.value
			if units != "si" {
				temp = temp*9/5 + 32
			}
			c.samples = append(c.samples, sample{xOf(t), temp, true})
		}
	}
	c.mergeObserved(obs, start, now, xOf, units)
	c.freeze = 32
	if units == "si" {
		c.freeze, c.Freeze = 0, "0°"
	}
	if lo, hi, ok := c.tempRange(); ok {
		c.setScale(lo, hi)
	}

	c.fillBars(grid, days, start, end, today, now, units, barMode, seen)
	c.fillWind(grid, days, start, end, now, units, seen)
	c.fillSky(grid, start, end, now)
	return c
}

// Bar is one 6-hour bucket of the chart.
type Bar struct {
	Height float64 `json:"h"`     // 0-100 % of the chart height, against its kind's scale
	Kind   string  `json:"kind"`  // "snow", "rain", or "" for none
	Shade  string  `json:"shade"` // Framework bg-- shade
	// Observed marks a bar measured at nearby stations rather than forecast.
	Observed bool `json:"observed"`
}

var barShades = map[string]string{"snow": "gray-35", "rain": "gray-55"}

// Bar scales, per 6 hours. They never change, so the bars read the same on every screen and
// every day. The tallest bar is maxBarPct of the chart, leaving the top for the temperature line
// and the wind: 6″ of snow (0.6″ of rain) reaches it, half that reaches half of it, height is
// proportional to the amount, and anything heavier stops there, with the storm's label giving the
// real number. Snow and rain use the usual 10:1 snow-to-water ratio, so equal heights hold about
// the same amount of water.
const (
	maxBarPct              = 75.0
	snowHalfIn, rainHalfIn = 3.0, 0.3 // half of the tallest bar
	snowHalfCm, rainHalfMm = 7.5, 7.5
)

// barHeight maps an amount to a percentage of the chart height: half (of the tallest bar) at
// half, maxBarPct at twice that and beyond.
func barHeight(amount, half float64) float64 {
	return math.Min(maxBarPct, math.Round(10*maxBarPct/2*amount/half)/10)
}

// fillBars buckets snowfall and precipitation into 6-hour bars and per-day totals.
//
// In "auto" mode a bucket with any snow is a snow bar (in inches of snow) and any other wet
// bucket is a rain bar (inches of liquid), each on its fixed scale, so a mountain pass
// shows both its rain days and its snow days. "snow" shows only snowfall, and "precip" shows
// all liquid precipitation (snow included, as water) as rain bars.
//
// With seen, the blocks that have already ended use what the stations measured instead: new
// snow from snow-depth rises and rain from the precipitation gauges (see observed).
func (c *Chart) fillBars(grid *GridData, days []Day, start, end, today, now time.Time, units, mode string, seen *observed) {
	snowIvs := grid.Properties.SnowfallAmount.intervals()
	precipIvs := grid.Properties.QuantitativePrecipitation.intervals()
	snowConv, rainConv := 1/25.4, 1/25.4 // forecast mm -> in
	obsSnowConv, obsRainConv := 1.0, 1.0 // observed inches -> display units
	snowHalf, rainHalf := snowHalfIn, rainHalfIn
	if units == "si" {
		snowConv, rainConv = 0.1, 1 // mm -> cm, mm
		obsSnowConv, obsRainConv = 2.54, 25.4
		snowHalf, rainHalf = snowHalfCm, rainHalfMm
	}
	if mode != "snow" && mode != "precip" {
		mode = "auto"
	}
	c.BarKind = mode

	type bucket struct {
		snow, rain float64
		observed   bool
	}
	buckets := []bucket{}
	anyAmount := false
	for t := start; t.Before(end); t = t.Add(barHours * time.Hour) {
		next := t.Add(barHours * time.Hour)
		sn := amountBetween(snowIvs, t, next) * snowConv
		pr := amountBetween(precipIvs, t, next) * rainConv
		b := bucket{}
		if seen != nil && !next.After(now) {
			// Each kind is measured only where there are sensors for it.
			if len(seen.depths) > 0 {
				sn = seen.snow(t, next, barSnowMinRise) * obsSnowConv
			}
			if len(seen.gauges) > 0 {
				pr = seen.rain(t, next) * obsRainConv
			}
			b.observed = len(seen.depths) > 0 || len(seen.gauges) > 0
		}
		switch {
		case mode == "precip":
			b.rain = pr
		case mode == "snow":
			b.snow = sn
		case sn >= 0.01: // auto: any measurable snow makes it a snow bucket
			b.snow = sn
		default:
			b.rain = pr
		}
		buckets = append(buckets, b)
		anyAmount = anyAmount || b.snow > 0 || b.rain > 0
	}

	for _, b := range buckets {
		bar := Bar{}
		switch {
		case b.snow > 0:
			bar = Bar{barHeight(b.snow, snowHalf), "snow", barShades["snow"], b.observed}
		case b.rain > 0:
			bar = Bar{barHeight(b.rain, rainHalf), "rain", barShades["rain"], b.observed}
		}
		c.Bars = append(c.Bars, bar)
	}
	c.HasAmount = anyAmount

	rainWord := "rain"
	if mode == "precip" {
		rainWord = "precip"
	}
	flurries, sprinkles := flurriesIn, sprinklesIn
	if units == "si" {
		flurries, sprinkles = flurriesCm, sprinklesMm
	}
	perDay := 24 / barHours
	for i := range days {
		sn, rn := 0.0, 0.0
		for _, b := range buckets[min(i*perDay, len(buckets)):min((i+1)*perDay, len(buckets))] {
			sn, rn = sn+b.snow, rn+b.rain
		}
		days[i].Snow = formatAmount(sn, "snow", units)
		days[i].Rain = formatAmount(rn, "rain", units)
		// Totals add up the amounts as shown, so they always match the day labels.
		if days[i].Snow != "" {
			c.Snow += roundAmount(sn, "snow", units)
		}
		if days[i].Rain != "" {
			c.Rain += roundAmount(rn, "rain", units)
		}
		days[i].Amounts = []string{}
		if a := describeAmount(sn, roundAmount(sn, "snow", units), days[i].Snow, "snow", "Flurries", flurries); a != "" {
			days[i].Amounts = append(days[i].Amounts, a)
		}
		if a := describeAmount(rn, roundAmount(rn, "rain", units), days[i].Rain, rainWord, "Sprinkles", sprinkles); a != "" {
			days[i].Amounts = append(days[i].Amounts, a)
		}
	}

	// Storms: runs of wet blocks, each labeled with its totals. A single dry block between two runs
	// is a lull, not the end of a storm; and storms whose labels would collide are combined.
	minSnow, minRain, stormSnow := stormMinSnowIn, stormMinRainIn, stormLabelSnowIn
	if units == "si" {
		minSnow, minRain, stormSnow = stormMinSnowCm, stormMinRainMm, stormLabelSnowCm
	}
	label := func(r [2]int) (Storm, bool) {
		sn, rn := 0.0, 0.0
		for _, b := range buckets[r[0] : r[1]+1] {
			sn, rn = sn+b.snow, rn+b.rain
		}
		s := Storm{X: runCenter(r, len(buckets)), Labels: []string{}}
		if roundAmount(sn, "snow", units) >= stormSnow {
			s.Labels = append(s.Labels, formatAmount(sn, "snow", units))
		}
		if roundAmount(rn, "rain", units) >= sprinkles {
			s.Labels = append(s.Labels, formatAmount(rn, "rain", units))
		}
		return s, len(s.Labels) > 0
	}
	spans := joinRuns(runs(len(buckets), func(k int) bool { return buckets[k].snow >= minSnow || buckets[k].rain >= minRain }), stormMaxLull)
	// What fell and what's to come are told apart, and a long wet stretch is split at its clear lulls
	// (compared as water, snow at 10:1).
	snowWater := 0.1
	if units == "si" {
		snowWater = 1 // cm of snow to mm of water
	}
	water := make([]float64, len(buckets))
	measured := make([]bool, len(buckets))
	for k, b := range buckets {
		water[k], measured[k] = b.snow*snowWater+b.rain, b.observed
	}
	spans = splitStorms(spans, water, measured)
	labeled := [][2]int{}
	for _, r := range spans {
		if _, ok := label(r); !ok {
			continue
		}
		if n := len(labeled); n > 0 {
			prev, _ := label(labeled[n-1])
			cur, _ := label(r)
			if cur.X-prev.X < minStormLabelGap {
				labeled[n-1][1] = r[1] // too close to label apart: one storm
				continue
			}
		}
		labeled = append(labeled, r)
	}
	c.Storms = []Storm{}
	for _, r := range labeled {
		if s, ok := label(r); ok {
			c.Storms = append(c.Storms, s)
		}
	}

	// What's still to come today (the block we're in counts), for the current-conditions icon.
	c.flurries, c.sprinkles = flurries, sprinkles
	for k, b := range buckets {
		from := start.Add(time.Duration(k) * barHours * time.Hour)
		if from.Add(barHours*time.Hour).After(now) && from.Before(today.AddDate(0, 0, 1)) {
			c.restSnow, c.restRain = c.restSnow+b.snow, c.restRain+b.rain
		}
	}

	parts := []string{}
	if s := formatAmount(c.Snow, "snow", units); s != "" {
		parts = append(parts, "Snow "+s)
	}
	if r := formatAmount(c.Rain, "rain", units); r != "" {
		parts = append(parts, strings.ToUpper(rainWord[:1])+rainWord[1:]+" "+r)
	}
	c.Label = strings.Join(parts, " · ")
	if c.Label == "" {
		c.Label = "No precipitation"
	}
}

// mergeObserved replaces the forecast for hours already past with a station's hourly readings.
// NWS forecasts start when they're issued, which can leave the morning blank; the readings
// also show what actually happened. The line runs through the latest reading into the forecast.
func (c *Chart) mergeObserved(obs *stationSeries, start, now time.Time, xOf func(time.Time) float64, units string) {
	if obs == nil || len(obs.Times) == 0 {
		return
	}
	toUnits := func(f float64) float64 {
		if units == "si" {
			return (f - 32) * 5 / 9
		}
		return f
	}
	hours := obs.hourly()
	past := []sample{}
	for t := start; t.Before(now); t = t.Add(time.Hour) {
		mid := t.Add(30 * time.Minute)
		if v, ok := hours[t.Unix()]; ok && mid.Before(now) {
			past = append(past, sample{x: xOf(mid), t: toUnits(v)})
		}
	}
	last := obs.latest()
	if !last.ObservedAt.Before(start) {
		past = append(past, sample{x: xOf(last.ObservedAt), t: toUnits(last.TempF)})
	}
	if len(past) == 0 {
		return
	}
	nowX := xOf(now)
	for _, s := range c.samples {
		if s.x >= nowX {
			past = append(past, s)
		}
	}
	c.samples = past
}

// nowFadeHours is how long the forecast takes to return to its own values after being shifted to
// meet the current temperature (see anchorNow).
const nowFadeHours = 6.0

// anchorNow puts the current, measured temperature (display units) on the line at the current time,
// so the dot shows what's measured rather than what was forecast for this hour. The forecast after
// it is shifted by its error now, fading out over nowFadeHours, so the line runs from the readings
// through the dot and eases into the forecast instead of jumping to it.
func (c *Chart) anchorNow(temp float64) {
	if c.Days == 0 {
		return
	}
	xPerHour := 1000 / float64(c.Days*24)
	// The forecast's own value now, from the forecast samples around it.
	var before, after *sample
	for i := range c.samples {
		s := &c.samples[i]
		if !s.forecast {
			continue
		}
		if s.x <= c.NowX {
			before = s
		} else if after == nil {
			after = s
		}
	}
	predicted := math.NaN()
	switch {
	case before != nil && after != nil:
		predicted = before.t + (after.t-before.t)*(c.NowX-before.x)/(after.x-before.x)
	case after != nil:
		predicted = after.t
	case before != nil:
		predicted = before.t
	}
	kept := []sample{}
	for _, s := range c.samples {
		// A forecast point just before now (even by a rounding error) is superseded by the reading.
		if s.forecast && s.x < c.NowX && s.x > c.NowX-xPerHour {
			continue
		}
		if s.forecast && !math.IsNaN(predicted) {
			if h := (s.x - c.NowX) / xPerHour; h >= 0 && h < nowFadeHours {
				s.t += (temp - predicted) * (1 - h/nowFadeHours)
			}
		}
		if s.x != c.NowX {
			kept = append(kept, s)
		}
	}
	kept = append(kept, sample{x: c.NowX, t: temp})
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].x < kept[j].x })
	c.samples = kept
	if lo, hi, ok := c.tempRange(); ok {
		c.setScale(lo, hi)
	}
}

// tempRange returns the chart's temperature extremes, rounded out to a multiple of 5 so the
// line never touches the top or bottom edge, with the top raised (by tempHeadroom of the range,
// also in 5s) so the line stays clear of the clouds, sun and wind at the top.
func (c *Chart) tempRange() (int, int, bool) {
	if len(c.samples) < 2 {
		return 0, 0, false
	}
	lo, hi := c.samples[0].t, c.samples[0].t
	for _, s := range c.samples {
		lo, hi = math.Min(lo, s.t), math.Max(hi, s.t)
	}
	l, h := math.Floor((lo-1)/5)*5, math.Ceil((hi+1)/5)*5
	h += math.Ceil((h-l)*tempHeadroom/5) * 5
	return int(l), int(h), true
}

// tempHeadroom is how much higher than the range the chart's top goes, as a share of the range.
const tempHeadroom = 0.3

// setScale (re)draws the temperature line and freezing line for a chart spanning lo..hi.
func (c *Chart) setScale(lo, hi int) {
	c.TempMin, c.TempMax = lo, hi
	yOf := func(t float64) float64 {
		return math.Round((1-(t-float64(lo))/float64(hi-lo))*1000) / 10
	}
	var b strings.Builder
	for i, s := range c.samples {
		cmd := "L"
		if i == 0 {
			cmd = "M"
		}
		fmt.Fprintf(&b, "%s%.1f,%.1f", cmd, s.x, yOf(s.t))
	}
	c.TempPath = b.String()

	// Where the line is at the current time, interpolating between the hourly samples around it.
	c.NowY = nil
	for i := 1; i < len(c.samples); i++ {
		a, z := c.samples[i-1], c.samples[i]
		if a.x <= c.NowX && c.NowX <= z.x && z.x > a.x {
			y := yOf(a.t + (z.t-a.t)*(c.NowX-a.x)/(z.x-a.x))
			c.NowY = &y
			break
		}
	}

	c.FreezeY = nil
	if c.freeze > float64(lo) && c.freeze < float64(hi) {
		y := yOf(c.freeze)
		c.FreezeY = &y
	}
}

// ShareScale puts every chart on one temperature scale, wide enough for all of them, so
// stacked locations can be compared at a glance.
func ShareScale(charts []*Chart) {
	lo, hi, found := 0, 0, false
	for _, c := range charts {
		if c == nil {
			continue
		}
		if l, h, ok := c.tempRange(); ok {
			if !found {
				lo, hi, found = l, h, true
			}
			lo, hi = min(lo, l), max(hi, h)
		}
	}
	for _, c := range charts {
		if c != nil && len(c.samples) > 1 {
			c.setScale(lo, hi)
		}
	}
}

// formatAmount gives a short display amount for a day, or "" when it's effectively zero.
func formatAmount(v float64, kind, units string) string {
	switch {
	case kind == "snow" && units != "si" && v < 0.05,
		kind == "snow" && units == "si" && v < 0.1,
		kind == "rain" && units != "si" && v < 0.005,
		kind == "rain" && units == "si" && v < 0.1:
		return ""
	}
	unit := "″"
	if units == "si" {
		unit = "cm"
		if kind == "rain" {
			unit = "mm"
		}
	}
	return trimAmount(v, kind, units) + unit
}

// Below these daily amounts a number means little, so the chart says "Flurries" or "Sprinkles":
// under 0.1″ of rain a day is damp at most, and under an inch of new snow doesn't change the
// skiing. The two match at the usual 10:1 snow-to-water ratio.
const (
	flurriesIn, sprinklesIn = 1.0, 0.10
	flurriesCm, sprinklesMm = 2.5, 2.5
)

// describeAmount is how a day's amount reads under the chart: shown plus word ("0.8″ snow"),
// light ("Flurries", "Sprinkles") for anything above zero but under limit, or "" for none.
// The limit applies to the amount as it would be shown (rounded is v at display precision), so
// 0.095″ of rain, which would read "0.10″", isn't called sprinkles.
func describeAmount(v, rounded float64, shown, word, light string, limit float64) string {
	switch {
	case v <= 0:
		return ""
	case rounded < limit:
		return light
	default:
		return shown + " " + word
	}
}

// roundAmount rounds to the precision amounts are shown at: hundredths of an inch of rain,
// tenths otherwise.
func roundAmount(v float64, kind, units string) float64 {
	if kind == "rain" && units != "si" {
		return math.Round(v*100) / 100
	}
	return math.Round(v*10) / 10
}

func trimAmount(v float64, kind, units string) string {
	if kind == "rain" && units != "si" {
		return strconv.FormatFloat(roundAmount(v, kind, units), 'f', 2, 64)
	}
	return strconv.FormatFloat(roundAmount(v, kind, units), 'f', 1, 64)
}

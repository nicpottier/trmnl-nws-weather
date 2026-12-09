package forecast

import "math"

// Storm is one label under the chart, for a run of wet (or windy) 6-hour blocks: its totals,
// e.g. ["4.0″", "0.30″"] for snow then rain, centered at X (0-100 % across the plot).
type Storm struct {
	X      float64  `json:"x"`
	Labels []string `json:"labels"`
}

// A block counts toward a storm when it gets at least this much. Lighter blocks between two wet
// ones split them into separate storms, so a week of drizzle with two real storms reads as two.
const (
	stormMinRainIn, stormMinSnowIn = 0.02, 0.2
	stormMinRainMm, stormMinSnowCm = 0.5, 0.5
)

// A storm's snow gets a number once it adds up to half an inch: lighter than the daily "Flurries"
// cutoff, since the bars and falling snow already show where it is and the number says how much.
const stormLabelSnowIn, stormLabelSnowCm = 0.5, 1.0

// stormMaxLull is how many dry blocks in a row can sit inside one storm; minStormLabelGap is how
// close (in % of the chart's width) two storms' labels can be before the storms are combined. A
// label is about 7% wide on a TRMNL X.
const (
	stormMaxLull     = 1
	minStormLabelGap = 10.0
)

// joinRuns merges runs separated by at most maxGap indexes.
func joinRuns(runs [][2]int, maxGap int) [][2]int {
	out := [][2]int{}
	for _, r := range runs {
		if n := len(out); n > 0 && r[0]-out[n-1][1]-1 <= maxGap {
			out[n-1][1] = r[1]
			continue
		}
		out = append(out, r)
	}
	return out
}

// runs returns the [first, last] index of each run of consecutive blocks for which in is true.
func runs(n int, in func(int) bool) [][2]int {
	out := [][2]int{}
	for k := 0; k < n; k++ {
		if !in(k) {
			continue
		}
		start := k
		for k+1 < n && in(k+1) {
			k++
		}
		out = append(out, [2]int{start, k})
	}
	return out
}

// runCenter is the middle of a run as a percentage across n blocks, kept far enough from the
// edges that a centered label fits.
func runCenter(r [2]int, n int) float64 {
	x := float64(r[0]+r[1]+1) / 2 / float64(n) * 100
	return math.Round(math.Min(96, math.Max(4, x))*10) / 10
}

// A storm is split at a lull, measured against the smaller peak on either side: a single 6-hour
// block under stormDryBlock of it (all but dry), or 12 hours or more under stormValley of it.
// Shorter or shallower lulls are a storm catching its breath.
const (
	stormDryBlock = 0.05
	stormValley   = 0.2
)

// splitStorms splits runs where measured blocks give way to forecast ones, then at their clearest
// lulls (see stormValley), deepest first, so each storm's label sits under one wave of weather.
func splitStorms(spans [][2]int, water []float64, measured []bool) [][2]int {
	out := [][2]int{}
	for _, r := range spans {
		from := r[0]
		for k := r[0] + 1; k <= r[1]; k++ {
			if measured[k] != measured[k-1] {
				out = append(out, splitAtLulls([2]int{from, k - 1}, water)...)
				from = k
			}
		}
		out = append(out, splitAtLulls([2]int{from, r[1]}, water)...)
	}
	return out
}

func splitAtLulls(r [2]int, water []float64) [][2]int {
	peak := func(from, to int) float64 {
		p := 0.0
		for k := from; k <= to; k++ {
			p = math.Max(p, water[k])
		}
		return p
	}
	best, depth := -1, 1.0
	for k := r[0] + 1; k < r[1]; k++ {
		side := math.Min(peak(r[0], k-1), peak(k+1, r[1]))
		if side <= 0 {
			continue
		}
		d := water[k] / side
		low := func(j int) bool { return j != k && j >= r[0] && j <= r[1] && water[j]/side < stormValley }
		if (d < stormDryBlock || (d < stormValley && (low(k-1) || low(k+1)))) && d < depth {
			best, depth = k, d
		}
	}
	if best < 0 {
		return [][2]int{r}
	}
	// The lull itself goes with whichever side it's closer to in amount.
	cut := best
	if water[best-1] < water[best+1] {
		cut = best - 1
	}
	return append(splitAtLulls([2]int{r[0], cut}, water), splitAtLulls([2]int{cut + 1, r[1]}, water)...)
}

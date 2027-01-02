package history

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/thushan/olla/internal/adapter/stats"
)

// The buckets are part of the file format: eight for each doubling, from 10 ms to some 90
// hours. A percentile is then off by less than a tenth, however many hours were added up.
const (
	firstBound   = 0.01
	perDoubling  = 8
	lastBucket   = 25 * perDoubling
	maxCount     = 1 << 50 // beyond that a file is damaged
	maxHistogram = 2 * (lastBucket + 1)
)

// histogram counts durations in seconds.
type histogram struct {
	buckets []bucket // by index, without empty ones
	sum     float64
	n       int64
}

type bucket struct{ index, n int64 }

func bucketOf(seconds float64) int64 {
	if !(seconds > firstBound) { // NaN too
		return 0
	}
	return int64(min(lastBucket, math.Ceil(perDoubling*math.Log2(seconds/firstBound))))
}

// bounds returns what a bucket lies between.
func bounds(index int64) (low, high float64) {
	high = firstBound * math.Exp2(float64(index)/perDoubling)
	if index > 0 {
		low = firstBound * math.Exp2(float64(index-1)/perDoubling)
	}
	return low, high
}

func (h *histogram) add(seconds float64) {
	seconds = max(0, seconds)
	h.count(bucketOf(seconds), 1)
	h.sum += seconds
}

func (h *histogram) count(index, n int64) {
	at, found := slices.BinarySearchFunc(h.buckets, index, func(b bucket, index int64) int { return cmp.Compare(b.index, index) })
	if !found {
		h.buckets = slices.Insert(h.buckets, at, bucket{index: index})
	}
	h.buckets[at].n += n
	h.n += n
}

func (h *histogram) merge(other *histogram) {
	for _, b := range other.buckets {
		h.count(b.index, b.n)
	}
	h.sum += other.sum
}

// quantile returns the value that share of the others are below, or 0 if there are none.
func (h *histogram) quantile(share float64) float64 {
	if h.n == 0 {
		return 0
	}
	place := min(share*float64(h.n-1), float64(h.n-1))
	below := math.Floor(place)
	low, high := h.at(below), h.at(math.Ceil(place))
	return low + (high-low)*(place-below)
}

// at returns the value of the kth request counted from none, taken as the middle of the part of
// its bucket that is its own. Two of them may lie in buckets far apart, and then the truth is
// anywhere between the two: quantile blends them rather than answering with the nearer one.
func (h *histogram) at(k float64) float64 {
	before := int64(0)
	for _, b := range h.buckets {
		if float64(before+b.n) > k {
			low, high := bounds(b.index)
			return low + (high-low)*(k-float64(before)+0.5)/float64(b.n)
		}
		before += b.n
	}
	return 0
}

// above returns how many lie in higher buckets than seconds.
func (h *histogram) above(seconds float64) (n int64) {
	limit := bucketOf(seconds)
	for _, b := range h.buckets {
		if b.index > limit {
			n += b.n
		}
	}
	return n
}

func (h *histogram) mean() float64 { return h.sum / float64(max(1, h.n)) }

// spread describes the values in the words of the other statistics, or returns nil for none.
func (h *histogram) spread() *stats.Spread {
	if h.n == 0 {
		return nil
	}
	return &stats.Spread{Mean: h.mean(), Median: h.quantile(0.5), P90: h.quantile(0.9), Samples: int(h.n)}
}

// histogramText is a histogram in a file: the buckets as index, count, index, count.
type histogramText struct {
	Buckets []int64 `json:"b"`
	Sum     float64 `json:"s"`
}

// IsZero has an empty one left out.
func (h histogram) IsZero() bool { return h.n == 0 }

func (h histogram) MarshalJSON() ([]byte, error) {
	text := histogramText{Sum: math.Round(h.sum*1000) / 1000, Buckets: make([]int64, 0, 2*len(h.buckets))}
	for _, b := range h.buckets {
		text.Buckets = append(text.Buckets, b.index, b.n)
	}
	return json.Marshal(text)
}

var errNoHistogram = errors.New("not a histogram")

func (h *histogram) UnmarshalJSON(data []byte) error {
	var text histogramText
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if len(text.Buckets)%2 != 0 || len(text.Buckets) > maxHistogram || !isAmount(text.Sum) {
		return errNoHistogram
	}
	read := histogram{sum: text.Sum}
	for pair := range slices.Chunk(text.Buckets, 2) {
		if pair[0] < 0 || pair[0] > lastBucket || pair[1] < 0 || pair[1] > maxCount {
			return errNoHistogram
		}
		if pair[1] > 0 {
			read.count(pair[0], pair[1])
		}
	}
	*h = read
	return nil
}

// isAmount reports whether a sum may come from adding up.
func isAmount(x float64) bool { return x >= 0 && x < maxCount }

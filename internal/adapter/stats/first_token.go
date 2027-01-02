package stats

import (
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// speedWindow is how far back the measurements that a choice among hosts goes by. A host that
// has been quiet since says nothing about how quick it is now.
const speedWindow = 10 * time.Minute

// waitBuckets divides the requests of one model on one host by how many ran beside them, so
// that the wait of a host as busy as now can be read from what it took when it was as busy.
const waitBuckets = 5

// hostSpeed is what requests of one model on one host took. It is added to as each ends, so
// that reading it costs a map lookup and no work over the whole log.
type hostSpeed struct {
	// at is when the newest of them ended.
	at time.Time
	// count is how many ended there within the window.
	count int
	// reading holds the tokens that had to be read and the seconds it took.
	reading rate
	// waits holds, by how many others ran beside the request, the sums and the counts of the
	// seconds until the host began. The last bucket is everything above it.
	waits [waitBuckets][2]float64
	// prompt and cached are the sums of the prompts and of the parts already read there, so
	// that a prompt that is known to be mostly cached is not counted in full.
	prompt, cached float64
	// unread is the sum of the parts that had to be read, and read how many said, for a
	// prompt that nobody counts.
	unread      float64
	readSamples int
}

type speedKey struct{ model, host string }

// FirstToken says how soon the first token would come of a request of prompt tokens on host,
// with busy requests already running there, and how many requests it is measured from. Seconds
// is 0 when too little has been measured there for it to say anything, which is not the same as
// quick. A prompt of 0 uses what the usual prompt of that model there cost. held says that this
// chat is known to be on the host, so that only the part of the prompt it has not read there is
// counted; a chat the host has never seen is read in full, however much of the prompts of other
// chats it has read.
func (l *RequestLog) FirstToken(model, host string, prompt, busy int64, held bool) (seconds float64, samples int) {
	if l == nil {
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	speed := l.speeds[speedKey{strings.ToLower(model), host}]
	if speed == nil || speed.count < minEstimateSamples || time.Since(speed.at) > speedWindow {
		return 0, 0
	}
	tps := speed.reading.perSecond()
	if !tps.Known || tps.Value <= 0 {
		return 0, 0
	}
	seconds = speed.readOf(prompt, held) / tps.Value
	if wait, ok := speed.waitAt(busy); ok {
		seconds += wait
	}
	return seconds, speed.count
}

// readOf is the part of prompt that the host has not read before.
func (s *hostSpeed) readOf(prompt int64, held bool) float64 {
	if prompt <= 0 {
		return max(0, s.unread) / float64(max(1, s.readSamples)) // the usual prompt of that model there
	}
	if !held || s.prompt <= 0 {
		return float64(prompt)
	}
	// As much of it as the host has had of this model's prompts before is already there, so
	// only the rest has to be read. A chat it has never seen is read in full.
	return max(0, float64(prompt)*(1-min(1, max(0, s.cached/s.prompt))))
}

// waitAt is the usual wait until the first token with about busy others running.
func (s *hostSpeed) waitAt(busy int64) (seconds float64, ok bool) {
	bucket := min(max(busy, 0), waitBuckets-1)
	if w := s.waits[bucket]; w[1] > 0 {
		return w[0] / w[1], true
	}
	var sum float64
	var count int
	for _, w := range s.waits {
		sum, count = sum+w[0], count+int(w[1])
	}
	if count == 0 {
		return 0, false
	}
	return sum / float64(count), true
}

// measure adds record to what is known of its host, so that the next request can be told which
// of them would begin soonest. The caller holds the lock.
func (l *RequestLog) measure(record *domain.RequestRecord) {
	if l.speeds == nil || record.Host == "" || !record.End.Completed() {
		return
	}
	key := speedKey{strings.ToLower(record.Model), record.Host}
	speed := l.speeds[key]
	if speed == nil {
		speed = &hostSpeed{}
		l.speeds[key] = speed
	}
	if !speed.at.IsZero() && record.Ended.Sub(speed.at) > speedWindow {
		// The window has passed without a request here. What came before says nothing about
		// the host as it is, and an urgent request must not be sent by it.
		*speed = hostSpeed{}
	}
	speed.at = record.Ended
	speed.count++
	if unread := record.UncachedTokens(); unread.Known {
		speed.unread += max(0, float64(unread.Value))
		speed.readSamples++
		if unread.Value > 0 && !record.ReadMayWait && record.ReadS.Known && record.ReadS.Value > 0 {
			speed.reading.add(float64(unread.Value), record.ReadS.Value)
		}
	}
	if wait := record.WaitS; wait.Known && wait.Value >= 0 {
		bucket := min(max(int(record.OthersRunning.Value), 0), waitBuckets-1)
		if record.OthersRunning.Known {
			speed.waits[bucket][0] += wait.Value
			speed.waits[bucket][1]++
		} else {
			// Nobody said how busy it was, so it counts everywhere.
			for i := range speed.waits {
				speed.waits[i][0] += wait.Value
				speed.waits[i][1]++
			}
		}
	}
	if tokens := record.PromptTokens; tokens.Known && tokens.Value > 0 {
		speed.prompt += float64(tokens.Value)
		if cached := record.CachedTokens; cached.Known {
			speed.cached += max(0, float64(cached.Value))
		}
	}
}

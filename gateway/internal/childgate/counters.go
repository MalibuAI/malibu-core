package childgate

import (
	"strconv"
	"sync"
	"time"
)

// Counters keeps the only record of the gate: hourly totals for the whole
// service, with no key, account or text. Only closed hours are released,
// and any count under 5 shows as "<5".
type Counters struct {
	mu     sync.Mutex
	now    func() time.Time
	hour   int64
	cur    [nCounters]int64
	closed []HourTotals
}

const (
	cChecked = iota
	cBlockedFloor
	cBlockedClassifier
	cReplyCut
	cTooLong
	cErrors
	nCounters
)

// keepHours is how many closed hours are kept.
const keepHours = 48

// HourTotals is one closed hour.
type HourTotals struct {
	HourStart           time.Time `json:"hour_start"`
	Checked             string    `json:"checked"`
	BlockedByFloor      string    `json:"blocked_by_floor"`
	BlockedByClassifier string    `json:"blocked_by_classifier"`
	ReplyCut            string    `json:"reply_cut"`
	ChatTooLong         string    `json:"chat_too_long"`
	ClassifierErrors    string    `json:"classifier_errors"`
}

// NewCounters returns empty counters. now may be nil.
func NewCounters(now func() time.Time) *Counters {
	if now == nil {
		now = time.Now
	}
	return &Counters{now: now, hour: now().Unix() / 3600}
}

func (c *Counters) roll() {
	h := c.now().Unix() / 3600
	if h <= c.hour {
		// a clock stepping back keeps the current hour and its counts
		return
	}
	show := func(n int64) string {
		if n < 5 {
			return "<5"
		}
		return strconv.FormatInt(n, 10)
	}
	c.closed = append(c.closed, HourTotals{
		HourStart:           time.Unix(c.hour*3600, 0).UTC(),
		Checked:             show(c.cur[cChecked]),
		BlockedByFloor:      show(c.cur[cBlockedFloor]),
		BlockedByClassifier: show(c.cur[cBlockedClassifier]),
		ReplyCut:            show(c.cur[cReplyCut]),
		ChatTooLong:         show(c.cur[cTooLong]),
		ClassifierErrors:    show(c.cur[cErrors]),
	})
	if len(c.closed) > keepHours {
		c.closed = append([]HourTotals{}, c.closed[len(c.closed)-keepHours:]...)
	}
	c.hour = h
	c.cur = [nCounters]int64{}
}

func (c *Counters) add(i int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.roll()
	c.cur[i]++
	c.mu.Unlock()
}

// Closed returns the closed hours, oldest first.
func (c *Counters) Closed() []HourTotals {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll()
	return append([]HourTotals{}, c.closed...)
}

package review

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultMinHeadroomPct mirrors hive's autoscale.MinProviderHeadroomPct: under
	// it the reviewer pool stops dispatching new reviews.
	DefaultMinHeadroomPct = 10.0
	queuePath             = "/api/review/queue"
	headroomPath          = "/api/providers/headroom"
	pageSize              = 200
	maxPages              = 25
	maxBody               = 8 << 20
	defaultTimeout        = 15 * time.Second
	ciSuccess             = "success"
)

// HiveGate reads hive's read-only dashboard REST API:
//
//	GET /api/review/queue?limit=N&offset=M   per PR head: reviewed, pending_since, ci_state, superseded, labels
//	GET /api/providers/headroom              per provider: pct_remaining
//
// It sends only GET requests. Throttle state is derived here, because hive does
// not publish it as a field: throttled means the lowest provider headroom is
// under MinHeadroomPct (hive's own dispatch floor). See docs/review-readiness.md.
type HiveGate struct {
	BaseURL string // hive dashboard root, e.g. https://hive.example.org
	Repo    string // owner/name; only this repository's PRs are reported
	Token   string // optional bearer token for the dashboard
	// MinHeadroomPct is the throttle floor; DefaultMinHeadroomPct when zero.
	MinHeadroomPct float64
	HTTP           *http.Client
}

type hiveItem struct {
	Repo         string    `json:"repo"`
	Number       int       `json:"number"`
	HeadSHA      string    `json:"head_sha"`
	Reviewed     bool      `json:"reviewed"`
	CIState      string    `json:"ci_state"`
	PendingSince time.Time `json:"pending_since"`
	Superseded   *struct{} `json:"superseded"`
	// Optional timing fields. Older hive builds omit them; see docs/review-time.md.
	ReviewRequestedAt time.Time `json:"review_requested_at"`
	Perspectives      []struct {
		StartedAt time.Time `json:"started_at"`
		DoneAt    time.Time `json:"done_at"`
	} `json:"perspectives"`
	ThrottledIntervals []struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	} `json:"throttled_intervals"`
}

// Timing is the optional per head review timing hive reports. Every field is
// zero or empty when the hive API does not publish it.
type Timing struct {
	Number      int
	HeadSHA     string
	RequestedAt time.Time
	Starts      []time.Time
	Dones       []time.Time
	// Throttled are spans hive reports for the head; nil when not published.
	Throttled [][2]time.Time
}

// Timings returns the per head timing fields of /api/review/queue. Entries
// without any timing field are left out, so an older hive yields none.
func (g *HiveGate) Timings(ctx context.Context) ([]Timing, error) {
	var out []Timing
	for page := 0; page < maxPages; page++ {
		var q hiveQueue
		if err := g.get(ctx, fmt.Sprintf("%s?limit=%d&offset=%d", queuePath, pageSize, page*pageSize), &q); err != nil {
			return nil, err
		}
		for _, it := range q.Items {
			if g.Repo != "" && !strings.EqualFold(it.Repo, g.Repo) {
				continue
			}
			t := Timing{Number: it.Number, HeadSHA: it.HeadSHA, RequestedAt: it.ReviewRequestedAt}
			for _, p := range it.Perspectives {
				if !p.StartedAt.IsZero() {
					t.Starts = append(t.Starts, p.StartedAt)
				}
				if !p.DoneAt.IsZero() {
					t.Dones = append(t.Dones, p.DoneAt)
				}
			}
			for _, iv := range it.ThrottledIntervals {
				t.Throttled = append(t.Throttled, [2]time.Time{iv.Start, iv.End})
			}
			if !t.RequestedAt.IsZero() || len(t.Starts) > 0 || len(t.Dones) > 0 || len(t.Throttled) > 0 {
				out = append(out, t)
			}
		}
		if !q.HasMore {
			break
		}
	}
	return out, nil
}

type hiveQueue struct {
	HasMore bool       `json:"has_more"`
	Items   []hiveItem `json:"items"`
}

type hiveHeadroom struct {
	Providers []struct {
		Available    bool `json:"available"`
		PctRemaining int  `json:"pct_remaining"`
	} `json:"providers"`
	Readings bool `json:"readings"`
}

// Report implements Gate.
func (g *HiveGate) Report(ctx context.Context) (Report, error) {
	capy, err := g.capacity(ctx)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Capacity: capy}
	for page := 0; page < maxPages; page++ {
		var q hiveQueue
		path := fmt.Sprintf("%s?limit=%d&offset=%d", queuePath, pageSize, page*pageSize)
		if err := g.get(ctx, path, &q); err != nil {
			return Report{}, err
		}
		for _, it := range q.Items {
			if g.Repo != "" && !strings.EqualFold(it.Repo, g.Repo) {
				continue
			}
			rep.Entries = append(rep.Entries, g.entry(it, capy))
		}
		if !q.HasMore {
			break
		}
	}
	return rep, nil
}

func (g *HiveGate) entry(it hiveItem, c Capacity) Entry {
	e := Entry{Number: it.Number, HeadSHA: it.HeadSHA, State: Pending, WaitingSince: it.PendingSince,
		CIGreen: strings.EqualFold(it.CIState, ciSuccess), Restack: it.Superseded != nil}
	switch {
	case it.Reviewed:
		e.State = Ready
	case c.Throttled && it.PendingSince.IsZero():
		// Nothing was dispatched for this head and nothing can be.
		e.State = Throttled
	}
	return e
}

func (g *HiveGate) capacity(ctx context.Context) (Capacity, error) {
	floor := g.MinHeadroomPct
	if floor <= 0 {
		floor = DefaultMinHeadroomPct
	}
	c := Capacity{HeadroomPct: Unknown, FreeSlots: Unknown, MinHeadroomPct: floor}
	var h hiveHeadroom
	if err := g.get(ctx, headroomPath, &h); err != nil {
		return c, err
	}
	lowest := -1.0
	for _, p := range h.Providers {
		if !p.Available {
			continue
		}
		if v := float64(p.PctRemaining); lowest < 0 || v < lowest {
			lowest = v
		}
	}
	if h.Readings && lowest >= 0 {
		c.HeadroomPct = lowest
		c.Throttled = lowest < floor
	}
	return c, nil
}

func (g *HiveGate) get(ctx context.Context, path string, out any) error {
	u, err := url.JoinPath(g.BaseURL, "/")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(u, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	c := g.HTTP
	if c == nil {
		c = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hive %s: %s", path, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out)
}

var _ Gate = (*HiveGate)(nil)

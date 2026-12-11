// Package activity tracks request metadata in memory for broker operators.
package activity

import (
	"container/list"
	"context"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

type Status string

const (
	Received   Status = "received"
	Queued     Status = "queued"
	Processing Status = "processing"
	Completed  Status = "completed"
	Failed     Status = "failed"
	Canceled   Status = "canceled"
)

const (
	maxActiveRecords   = 10000
	maxFinishedRecords = 10000
	retention          = 24 * time.Hour
)

type TokenUsage struct {
	Input  uint64 `json:"input"`
	Output uint64 `json:"output"`
}

type Record struct {
	TargetWorker string      `json:"target_worker,omitempty"`
	TargetGroup  string      `json:"target_group,omitempty"`
	Service      string      `json:"service,omitempty"`
	ID           string      `json:"id"`
	Operation    string      `json:"operation"`
	Model        string      `json:"model,omitempty"`
	Tier         string      `json:"tier,omitempty"`
	UserID       string      `json:"user_id,omitempty"`
	ClientIP     string      `json:"client_ip,omitempty"`
	Status       Status      `json:"status"`
	WorkerID     string      `json:"worker_id,omitempty"`
	ReceivedAt   time.Time   `json:"received_at"`
	QueuedAt     *time.Time  `json:"queued_at,omitempty"`
	ProcessingAt *time.Time  `json:"processing_at,omitempty"`
	FinishedAt   *time.Time  `json:"finished_at,omitempty"`
	TokenUsage   *TokenUsage `json:"token_usage,omitempty"`
	ErrorCode    string      `json:"error_code,omitempty"`
}

type Snapshot struct {
	Ongoing       []Record `json:"ongoing"`
	Finished      []Record `json:"finished"`
	OngoingTotal  int      `json:"ongoing_total"`
	FinishedTotal int      `json:"finished_total"`
}

type Store struct {
	mu       sync.Mutex
	active   map[string]Record
	finished list.List
	timer    *time.Timer
}

func NewStore() *Store {
	return &Store{active: make(map[string]Record)}
}

type Request struct {
	store *Store
	id    string
}

type requestContext struct {
	store    *Store
	userID   string
	clientIP string
}

type contextKey struct{}

// Proxies is the set of direct peers allowed to supply identity headers.
type Proxies []netip.Prefix

func (p Proxies) Trusts(r *http.Request) bool {
	addr := peerAddress(r)
	for _, network := range p {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

func peerAddress(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, _ := netip.ParseAddr(host)
	return addr.Unmap()
}

// MaskClientIP keeps an IPv4 /24 or IPv6 /48 network prefix.
func MaskClientIP(value string) string {
	addr, err := netip.ParseAddr(value)
	if err != nil || addr.Zone() != "" {
		return ""
	}
	addr = addr.Unmap()
	if addr.Is4() {
		prefix := netip.PrefixFrom(addr, 24).Masked().Addr().String()
		return strings.TrimSuffix(prefix, ".0") + ".xxx"
	}
	return netip.PrefixFrom(addr, 48).Masked().String()
}

// MiddlewareWithMaskedIP records the client network and leaves out the user ID.
func (s *Store) MiddlewareWithMaskedIP(proxies Proxies) func(http.Handler) http.Handler {
	return s.middleware(proxies, false)
}

func (s *Store) Middleware(proxies Proxies) func(http.Handler) http.Handler {
	return s.middleware(proxies, true)
}

func (s *Store) middleware(proxies Proxies, captureIdentity bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			address := peerAddress(r)
			data := requestContext{store: s}
			if proxies.Trusts(r) {
				if values := r.Header.Values("X-Real-IP"); len(values) == 1 {
					if forwarded, err := netip.ParseAddr(strings.TrimSpace(values[0])); err == nil && forwarded.Zone() == "" {
						address = forwarded.Unmap()
					}
				}
				if captureIdentity {
					if values := r.Header.Values("X-User-Id"); len(values) == 1 {
						id := strings.TrimSpace(values[0])
						if len(id) <= 256 && !strings.Contains(id, ",") && strings.IndexFunc(id, unicode.IsControl) < 0 {
							data.userID = id
						}
					}
				}
			}
			if address.IsValid() {
				data.clientIP = address.String()
				if !captureIdentity {
					data.clientIP = MaskClientIP(data.clientIP)
				}
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, data)))
		})
	}
}

func Start(ctx context.Context, record Record) *Request {
	data, ok := ctx.Value(contextKey{}).(requestContext)
	if !ok {
		return nil
	}
	s := data.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.active) >= maxActiveRecords {
		return nil
	}
	record.ReceivedAt = time.Now().UTC()
	record.Status = Received
	record.UserID, record.ClientIP = data.userID, data.clientIP
	record.Model = clip(record.Model)
	record.TargetWorker = clip(record.TargetWorker)
	record.TargetGroup = clip(record.TargetGroup)
	record.Operation = clip(record.Operation)
	s.active[record.ID] = record
	return &Request{store: s, id: record.ID}
}

// Clip metadata originating in request fields or worker registrations.
func clip(value string) string {
	const maxBytes = 256
	if len(value) > maxBytes {
		return strings.ToValidUTF8(value[:maxBytes], "")
	}
	return value
}

func (r *Request) SetOperation(operation string) {
	if r == nil || operation == "" {
		return
	}
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.active[r.id]; ok {
		record.Operation = clip(operation)
		s.active[r.id] = record
	}
}

func (r *Request) Set(status Status, workerID string) {
	if r == nil {
		return
	}
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.active[r.id]
	if !ok {
		return
	}
	now := time.Now().UTC()
	switch status {
	case Queued:
		if record.QueuedAt == nil {
			record.QueuedAt = &now
		}
	case Processing:
		if record.ProcessingAt == nil {
			record.ProcessingAt = &now
		}
	default:
		return
	}
	record.Status = status
	if workerID != "" {
		record.WorkerID = clip(workerID)
	}
	s.active[r.id] = record
}

func (r *Request) Finish(status Status, code string) {
	r.finish(status, code, nil)
}

func (r *Request) FinishWithUsage(status Status, code string, input, output uint64) {
	var usage *TokenUsage
	if input != 0 || output != 0 {
		usage = &TokenUsage{Input: input, Output: output}
	}
	r.finish(status, code, usage)
}

func (r *Request) finish(status Status, code string, usage *TokenUsage) {
	if r == nil {
		return
	}
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.active[r.id]
	if !ok {
		return
	}
	now := time.Now().UTC()
	delete(s.active, r.id)
	record.Status, record.FinishedAt, record.ErrorCode = status, &now, clip(code)
	record.TokenUsage = usage
	s.finished.PushFront(record)
	s.pruneFinished(now)
	if s.timer == nil {
		s.schedulePrune(now)
	}
}

func (s *Store) pruneFinished(now time.Time) {
	for tail := s.finished.Back(); tail != nil; tail = s.finished.Back() {
		if s.finished.Len() <= maxFinishedRecords && tail.Value.(Record).FinishedAt.Add(retention).After(now) {
			break
		}
		s.finished.Remove(tail)
	}
}

func (s *Store) schedulePrune(now time.Time) {
	if tail := s.finished.Back(); tail != nil {
		s.timer = time.AfterFunc(tail.Value.(Record).FinishedAt.Add(retention).Sub(now), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			now := time.Now()
			s.pruneFinished(now)
			s.schedulePrune(now)
		})
	} else {
		s.timer = nil
	}
}

func (s *Store) Snapshot(limit, finishedOffset int) Snapshot {
	return s.SnapshotService(limit, finishedOffset, "")
}

func (s *Store) SnapshotService(limit, finishedOffset int, service string) Snapshot {
	s.mu.Lock()
	s.pruneFinished(time.Now())
	view := Snapshot{
		Ongoing: make([]Record, 0, len(s.active)), Finished: make([]Record, 0, min(limit, s.finished.Len())),
	}
	for _, record := range s.active {
		if service == "" || record.Service == service {
			view.Ongoing = append(view.Ongoing, record)
		}
	}
	view.OngoingTotal = len(view.Ongoing)
	for entry := s.finished.Front(); entry != nil; entry = entry.Next() {
		record := entry.Value.(Record)
		if service != "" && record.Service != service {
			continue
		}
		if view.FinishedTotal >= finishedOffset && len(view.Finished) < limit {
			view.Finished = append(view.Finished, record)
		}
		view.FinishedTotal++
		if service == "" && len(view.Finished) == limit {
			view.FinishedTotal = s.finished.Len()
			break
		}
	}
	s.mu.Unlock()
	sort.Slice(view.Ongoing, func(i, j int) bool {
		if view.Ongoing[i].ReceivedAt.Equal(view.Ongoing[j].ReceivedAt) {
			return view.Ongoing[i].ID < view.Ongoing[j].ID
		}
		return view.Ongoing[i].ReceivedAt.After(view.Ongoing[j].ReceivedAt)
	})
	if len(view.Ongoing) > limit {
		view.Ongoing = view.Ongoing[:limit]
	}
	return view
}

package eventstore

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubetiqlabs/runway/internal/config"
	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type memBackend struct {
	mu      sync.Mutex
	batches [][]domain.Event
	events  []domain.Event
	failN   int
}

func (m *memBackend) Driver() string                     { return "memory" }
func (m *memBackend) EnsureSchema(context.Context) error { return nil }
func (m *memBackend) InsertBatch(_ context.Context, events []domain.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failN > 0 {
		m.failN--
		return context.DeadlineExceeded
	}
	cp := append([]domain.Event(nil), events...)
	m.batches = append(m.batches, cp)
	m.events = append(m.events, cp...)
	return nil
}
func (m *memBackend) Query(_ context.Context, _ domain.EventFilter) ([]domain.Event, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.Event(nil), m.events...), len(m.events), nil
}
func (m *memBackend) QueryAgentMetrics(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]domain.AgentMetricPoint, error) {
	return nil, nil
}
func (m *memBackend) GetSummary(_ context.Context, _ time.Time) (*domain.EventSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &domain.EventSummary{
		Driver:      "memory",
		TotalEvents: int64(len(m.events)),
		ByCategory:  map[string]int64{},
		BySeverity:  map[string]int64{},
		Timeline:    []domain.EventVolumeBucket{},
	}, nil
}
func (m *memBackend) Prune(_ context.Context, opts domain.EventPruneOptions) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.events[:0]
	var deleted int64
	for _, ev := range m.events {
		match := ev.OccurredAt.Before(opts.Before)
		if match && opts.Category != "" && ev.Category != opts.Category {
			match = false
		}
		if match && opts.Severity != "" && ev.Severity != opts.Severity {
			match = false
		}
		if match {
			deleted++
		} else {
			kept = append(kept, ev)
		}
	}
	m.events = kept
	return deleted, nil
}
func (m *memBackend) PruneExpired(context.Context, int) error { return nil }
func (m *memBackend) Ping(context.Context) error              { return nil }
func (m *memBackend) Close(context.Context) error             { return nil }

func TestBufferedStoreBatchingRetryAndDrain(t *testing.T) {
	backend := &memBackend{failN: 1}
	store := NewBufferedStore(backend, config.EventStoreConfig{
		BatchSize:     3,
		FlushInterval: 40 * time.Millisecond,
		BufferSize:    32,
		RetentionDays: 30,
	}, zap.NewNop())

	for i := 0; i < 5; i++ {
		store.Publish(domain.Event{
			Category:  domain.EventCategoryAudit,
			EventType: "test.event",
			Message:   "hello",
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	stats := store.Stats()
	if stats.Published != 5 || stats.Flushed != 5 || stats.Dropped != 0 {
		t.Fatalf("unexpected stats after retry & drain: %+v", stats)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.events) != 5 {
		t.Fatalf("expected 5 flushed events, got %d", len(backend.events))
	}
	for _, ev := range backend.events {
		if ev.ID == uuid.Nil || ev.SchemaVersion != 1 || ev.OccurredAt.IsZero() {
			t.Fatalf("expected normalized event metadata, got %+v", ev)
		}
	}
}

func TestClickHouseBackendSchemaInsertAndQuery(t *testing.T) {
	var queries []string
	var insertedLines []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok.\n"))
			return
		case "/":
			if q := r.URL.Query().Get("query"); strings.HasPrefix(q, "INSERT INTO runway.events FORMAT JSONEachRow") {
				var reader io.Reader = r.Body
				if r.Header.Get("Content-Encoding") == "gzip" {
					gz, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Fatalf("gzip reader: %v", err)
					}
					defer gz.Close()
					reader = gz
				}
				raw, _ := io.ReadAll(reader)
				for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if line != "" {
						insertedLines = append(insertedLines, line)
					}
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			body, _ := io.ReadAll(r.Body)
			sqlText := string(body)
			queries = append(queries, sqlText)

			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(sqlText, "GROUP BY bucket_ts, category"):
				tsStr := strconv.FormatInt((time.Now().UTC().Unix()/300)*300, 10)
				_, _ = w.Write([]byte(`{"data":[{"bucket_ts":` + tsStr + `,"category":"webhook","cnt":"1"}]}`))
			case strings.Contains(sqlText, "SELECT count()"):
				_, _ = w.Write([]byte(`{"data":[{"cnt":"1"}]}`))
			case strings.Contains(sqlText, "FROM runway.events") && strings.Contains(sqlText, "LIMIT"):
				_, _ = w.Write([]byte(`{"data":[{"id":"` + uuid.NewString() + `","occurred_at":"2026-11-28T00:00:00.000000Z","category":"webhook","event_type":"webhook.processed","severity":"info","source":"webhook","actor_type":"","actor_id":"","actor_label":"github","resource_type":"delivery","resource_id":"del-1","correlation_id":"del-1","repo_full_name":"cubetiqlabs/runway","duration_ms":12,"status":"processed","message":"ok","payload":"{}","ip_address":"","schema_version":1}]}`))
			case strings.Contains(sqlText, "GROUP BY category"):
				_, _ = w.Write([]byte(`{"data":[{"category":"webhook","cnt":"1"}]}`))
			case strings.Contains(sqlText, "GROUP BY severity"):
				_, _ = w.Write([]byte(`{"data":[{"severity":"info","cnt":"1"}]}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ch, err := NewClickHouseBackend(config.EventStoreConfig{
		ClickHouseURL:      ts.URL,
		ClickHouseDatabase: "runway",
		ClickHouseUsername: "default",
		RetentionDays:      60,
	})
	if err != nil {
		t.Fatalf("NewClickHouseBackend: %v", err)
	}

	ctx := context.Background()
	if err := ch.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if err := ch.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if len(queries) < 2 || !strings.Contains(queries[1], "ENGINE = MergeTree()") || !strings.Contains(queries[1], "INTERVAL 60 DAY DELETE") {
		t.Fatalf("unexpected ClickHouse DDL queries: %v", queries)
	}

	err = ch.InsertBatch(ctx, []domain.Event{normalizeEvent(domain.Event{
		Category:      domain.EventCategoryWebhook,
		EventType:     "webhook.processed",
		CorrelationID: "del-1",
		RepoFullName:  "cubetiqlabs/runway",
		Payload:       json.RawMessage(`{"ok":true}`),
	})})
	if err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
	if len(insertedLines) != 1 || !strings.Contains(insertedLines[0], `"correlation_id":"del-1"`) {
		t.Fatalf("unexpected inserted JSONEachRow payload: %v", insertedLines)
	}

	items, total, err := ch.Query(ctx, domain.EventFilter{Category: "webhook", Search: "del-1"})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("Query failed: items=%d total=%d err=%v", len(items), total, err)
	}

	sum, err := ch.GetSummary(ctx, time.Now().Add(-time.Hour))
	if err != nil || sum.TotalEvents != 1 || sum.ByCategory["webhook"] != 1 {
		t.Fatalf("GetSummary failed: %+v err=%v", sum, err)
	}
}

func TestPostgresWhereBuilderAndMonthlyPartitionDDL(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ddl := monthlyPartitionDDL(now)
	if !strings.Contains(ddl, "events_2026_11") || !strings.Contains(ddl, "'2026-11-01'") || !strings.Contains(ddl, "'2026-12-01'") {
		t.Fatalf("unexpected partition DDL: %s", ddl)
	}

	where, args := buildPostgresWhere(domain.EventFilter{
		Category: "runner_log",
		Severity: "error",
		Search:   "100%_fail",
	})
	if !strings.Contains(where, "category = $1") || !strings.Contains(where, "severity = $2") || !strings.Contains(where, "ILIKE $3") {
		t.Fatalf("unexpected where clause: %s", where)
	}
	if len(args) != 3 || args[2] != `%100\%\_fail%` {
		t.Fatalf("unexpected escaped args: %v", args)
	}

	pts := []domain.AgentMetricPoint{
		{CPUUsagePercent: 30},
		{CPUUsagePercent: 20},
		{CPUUsagePercent: 10},
	}
	reverseMetricPoints(pts)
	if pts[0].CPUUsagePercent != 10 || pts[2].CPUUsagePercent != 30 {
		t.Fatalf("expected ascending chronological order after reverse, got %+v", pts)
	}
}

func TestEventTimelineAndPrune(t *testing.T) {
	now := time.Unix(1700000400, 0).UTC()
	since := now.Add(-15 * time.Minute)
	dur := bucketDurationForWindow(since, now)
	if dur != time.Minute {
		t.Fatalf("expected 1m bucket for 15m window, got %v", dur)
	}

	b1 := (since.Add(2*time.Minute).Unix() / 60) * 60
	raw := map[int64]map[string]int64{
		b1: {"webhook": 3, "audit": 2},
	}
	tl := buildEventTimeline(raw, since, now, dur)
	if len(tl) < 15 {
		t.Fatalf("expected >=15 gap-filled timeline buckets, got %d", len(tl))
	}
	found := false
	for _, b := range tl {
		if b.Timestamp.Unix() == b1 {
			found = true
			if b.Total != 5 || b.ByCategory["webhook"] != 3 || b.ByCategory["audit"] != 2 {
				t.Fatalf("unexpected bucket totals: %+v", b)
			}
		}
	}
	if !found {
		t.Fatalf("expected bucket %d present in timeline", b1)
	}

	backend := &memBackend{
		events: []domain.Event{
			{ID: uuid.New(), OccurredAt: now.Add(-48 * time.Hour), Category: "agent_metric", Severity: "info"},
			{ID: uuid.New(), OccurredAt: now.Add(-48 * time.Hour), Category: "audit", Severity: "warn"},
			{ID: uuid.New(), OccurredAt: now.Add(-1 * time.Hour), Category: "agent_metric", Severity: "info"},
		},
	}
	store := NewBufferedStore(backend, config.EventStoreConfig{BatchSize: 10, FlushInterval: 50 * time.Millisecond}, zap.NewNop())
	defer store.Close(context.Background())

	deleted, err := store.Prune(context.Background(), domain.EventPruneOptions{
		Before:   now.Add(-24 * time.Hour),
		Category: "agent_metric",
	})
	if err != nil || deleted != 1 {
		t.Fatalf("expected 1 pruned agent_metric event, got deleted=%d err=%v", deleted, err)
	}
	if len(backend.events) != 2 {
		t.Fatalf("expected 2 remaining events after scoped prune, got %d", len(backend.events))
	}

	// ClickHouse backend prune verifies count + ALTER TABLE DELETE query.
	var chQueries []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sqlText := string(body)
		chQueries = append(chQueries, sqlText)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(sqlText, "SELECT count()") {
			_, _ = w.Write([]byte(`{"data":[{"cnt":"42"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	ch, err := NewClickHouseBackend(config.EventStoreConfig{ClickHouseURL: ts.URL, ClickHouseDatabase: "runway"})
	if err != nil {
		t.Fatalf("NewClickHouseBackend: %v", err)
	}
	chDeleted, err := ch.Prune(context.Background(), domain.EventPruneOptions{
		Before:   now.Add(-7 * 24 * time.Hour),
		Severity: "info",
	})
	if err != nil || chDeleted != 42 {
		t.Fatalf("expected 42 deleted from ClickHouse mock, got %d err=%v", chDeleted, err)
	}
	if len(chQueries) < 2 || !strings.Contains(chQueries[1], "ALTER TABLE runway.events DELETE WHERE") {
		t.Fatalf("unexpected ClickHouse prune queries: %v", chQueries)
	}

	chQueries = nil
	allDeleted, err := ch.Prune(context.Background(), domain.EventPruneOptions{All: true})
	if err != nil || allDeleted != 42 {
		t.Fatalf("expected 42 deleted on ClickHouse full reset, got %d err=%v", allDeleted, err)
	}
	if len(chQueries) < 2 || !strings.Contains(chQueries[1], "TRUNCATE TABLE IF EXISTS runway.events") {
		t.Fatalf("expected TRUNCATE TABLE on unfiltered All reset, got %v", chQueries)
	}

	chQueries = nil
	catDeleted, err := ch.Prune(context.Background(), domain.EventPruneOptions{All: true, Category: "runner_log"})
	if err != nil || catDeleted != 42 {
		t.Fatalf("expected 42 deleted on ClickHouse category All reset, got %d err=%v", catDeleted, err)
	}
	if len(chQueries) < 2 || !strings.Contains(chQueries[1], "category = {category:String}") || strings.Contains(chQueries[1], "occurred_at <") {
		t.Fatalf("expected category-only DELETE on filtered All reset, got %v", chQueries)
	}
}

func TestEventCursorCodec(t *testing.T) {
	id := uuid.MustParse("01950f4b-8b76-7c31-9e1a-123456789abc")
	ts := time.Date(2026, 12, 25, 10, 20, 30, 123456789, time.UTC)

	for _, dir := range []string{"next", "prev"} {
		tok := EncodeEventCursor(dir, ts, id)
		if tok == "" {
			t.Fatalf("expected non-empty cursor for dir=%s", dir)
		}
		got, ok := DecodeEventCursor(tok)
		if !ok {
			t.Fatalf("DecodeEventCursor failed for %q", tok)
		}
		if got.Dir != dir || !got.OccurredAt.Equal(ts) || got.ID != id {
			t.Fatalf("round-trip mismatch: got=%+v want dir=%s ts=%v id=%s", got, dir, ts, id)
		}
	}

	if EncodeEventCursor("sideways", ts, id) != "" {
		t.Fatal("expected empty string for invalid direction")
	}
	if EncodeEventCursor("next", ts, uuid.Nil) != "" {
		t.Fatal("expected empty string for nil uuid")
	}
	for _, bad := range []string{"", "   ", "not-base64!!!", "bmV4dDoxMjM", "aW52YWxpZDoxMjM6MDE5NTBmNGItOGI3Ni03YzMxLTllMWEtMTIzNDU2Nzg5YWJj"} {
		if _, ok := DecodeEventCursor(bad); ok {
			t.Fatalf("expected DecodeEventCursor(%q) to return false", bad)
		}
	}
}

func TestCanUseRollupCount(t *testing.T) {
	now := time.Now().UTC()
	if !canUseRollupCount(domain.EventFilter{Category: "runner_log", Severity: "error", Since: &now, Until: &now}) {
		t.Fatal("expected category/severity/time filter to be rollup-count eligible")
	}
	for name, f := range map[string]domain.EventFilter{
		"event_type":     {EventType: "job.queued"},
		"resource_type":  {ResourceType: "agent"},
		"resource_id":    {ResourceID: "123"},
		"correlation_id": {CorrelationID: "abc"},
		"repo":           {Repo: "org/repo"},
		"search":         {Search: "timeout"},
	} {
		if canUseRollupCount(f) {
			t.Fatalf("expected %s filter to bypass rollup count", name)
		}
	}
}

func TestBuildPostgresKeysetClauseAllDirections(t *testing.T) {
	id := uuid.MustParse("01950f4b-8b76-7c31-9e1a-123456789abc")
	ts := time.Date(2026, 12, 25, 10, 20, 30, 0, time.UTC)

	cases := []struct {
		curDir  string
		sortDir string
		wantOp  string
		wantOrd string
		wantRev bool
	}{
		{"next", "desc", "<", "DESC", false},
		{"prev", "desc", ">", "ASC", true},
		{"next", "asc", ">", "ASC", false},
		{"prev", "asc", "<", "DESC", true},
	}
	for _, tc := range cases {
		cond, args, orderBy, rev := buildPostgresKeysetClause(EventCursor{Dir: tc.curDir, OccurredAt: ts, ID: id}, tc.sortDir, 3)
		wantCond := "(occurred_at, id) " + tc.wantOp + " ($3, $4)"
		wantOrder := "occurred_at " + tc.wantOrd + ", id " + tc.wantOrd
		if cond != wantCond || orderBy != wantOrder || rev != tc.wantRev || len(args) != 2 {
			t.Fatalf("case (%s,%s): got cond=%q order=%q rev=%v args=%v", tc.curDir, tc.sortDir, cond, orderBy, rev, args)
		}
	}
}

func TestAggregateRollupsDeterministicAndWatermark(t *testing.T) {
	wm := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	events := []domain.Event{
		{OccurredAt: wm.Add(-time.Second), Category: "runner_log", Severity: "info"}, // skipped (< wm)
		{OccurredAt: wm.Add(15 * time.Second), Category: "webhook", Severity: "info"},
		{OccurredAt: wm.Add(45 * time.Second), Category: "webhook", Severity: "info"},
		{OccurredAt: wm.Add(20 * time.Second), Category: "audit", Severity: "warn"},
		{OccurredAt: wm.Add(2 * time.Minute), Category: "audit", Severity: "info"},
		{OccurredAt: wm.Add(20 * time.Second), Category: "audit", Severity: "error"},
	}

	got := aggregateRollups(events, wm.UnixNano())
	if len(got) != 4 {
		t.Fatalf("expected 4 rollup entries, got %d: %+v", len(got), got)
	}
	if got[0].key.category != "audit" || got[0].key.severity != "error" || got[0].count != 1 {
		t.Fatalf("unexpected entry[0]: %+v", got[0])
	}
	if got[1].key.category != "audit" || got[1].key.severity != "warn" || got[1].count != 1 {
		t.Fatalf("unexpected entry[1]: %+v", got[1])
	}
	if got[2].key.category != "webhook" || got[2].key.severity != "info" || got[2].count != 2 {
		t.Fatalf("unexpected entry[2]: %+v", got[2])
	}
	if got[3].key.category != "audit" || got[3].key.severity != "info" || !got[3].key.bucketStart.Equal(wm.Add(2*time.Minute)) {
		t.Fatalf("unexpected entry[3]: %+v", got[3])
	}
}

package eventstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	pgEventSchemaAdvisoryLockID int64 = 7491028374620
	eventCountSoftCap                 = 10001
)

type rollupKey struct {
	bucketStart time.Time
	category    string
	severity    string
}

type rollupEntry struct {
	key   rollupKey
	count int64
}

// PostgresBackend stores events in a monthly range-partitioned PostgreSQL table
// backed by minute-level event_rollups for fast summaries and counts at 1M+ scale.
type PostgresBackend struct {
	db     *sql.DB
	ownsDB bool

	rollupsReady    atomic.Bool
	rollupWatermark atomic.Int64 // UnixNano; only active while !rollupsReady
	backfillOnce    sync.Once
	closeCh         chan struct{}
	closeOnce       sync.Once
	wg              sync.WaitGroup
}

func openPostgresDB(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres eventstore: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres eventstore: %w", err)
	}
	return db, nil
}

func NewPostgresBackend(db *sql.DB, ownsDB bool) *PostgresBackend {
	return &PostgresBackend{
		db:      db,
		ownsDB:  ownsDB,
		closeCh: make(chan struct{}),
	}
}

func (b *PostgresBackend) Driver() string { return "postgres" }

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (b *PostgresBackend) EnsureSchema(ctx context.Context) error {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire postgres connection for eventstore schema: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", pgEventSchemaAdvisoryLockID); err != nil {
		return fmt.Errorf("acquire eventstore schema advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", pgEventSchemaAdvisoryLockID)
	}()

	ddlStatements := []string{
		`CREATE TABLE IF NOT EXISTS events (
			id UUID NOT NULL,
			occurred_at TIMESTAMPTZ NOT NULL,
			category TEXT NOT NULL,
			event_type TEXT NOT NULL,
			severity TEXT NOT NULL DEFAULT 'info',
			source TEXT NOT NULL DEFAULT '',
			actor_type TEXT NOT NULL DEFAULT '',
			actor_id TEXT NOT NULL DEFAULT '',
			actor_label TEXT NOT NULL DEFAULT '',
			resource_type TEXT NOT NULL DEFAULT '',
			resource_id TEXT NOT NULL DEFAULT '',
			correlation_id TEXT NOT NULL DEFAULT '',
			repo_full_name TEXT NOT NULL DEFAULT '',
			duration_ms BIGINT NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT '',
			message TEXT NOT NULL DEFAULT '',
			payload JSONB NOT NULL DEFAULT '{}'::jsonb,
			ip_address TEXT NOT NULL DEFAULT '',
			schema_version SMALLINT NOT NULL DEFAULT 1,
			PRIMARY KEY (occurred_at, id)
		) PARTITION BY RANGE (occurred_at)`,
		`CREATE TABLE IF NOT EXISTS events_default PARTITION OF events DEFAULT`,
		`CREATE TABLE IF NOT EXISTS event_store_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS event_rollups (
			bucket_start TIMESTAMPTZ NOT NULL,
			category TEXT NOT NULL,
			severity TEXT NOT NULL,
			event_count BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (bucket_start, category, severity)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_event_rollups_cat_bucket ON event_rollups (category, bucket_start DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_event_rollups_sev_bucket ON event_rollups (severity, bucket_start DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_events_occurred_brin ON events USING BRIN (occurred_at)`,
		`CREATE INDEX IF NOT EXISTS idx_events_cat_time ON events (category, occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_events_cat_time_id ON events (category, occurred_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_events_res_time ON events (resource_type, resource_id, occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_events_type_time ON events (event_type, occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_events_corr ON events (correlation_id) WHERE correlation_id <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_events_agent_metrics ON events (resource_id, occurred_at DESC) INCLUDE (payload) WHERE category = 'agent_metric' AND resource_type = 'agent'`,
		`CREATE INDEX IF NOT EXISTS idx_events_non_info_sev_time ON events (severity, occurred_at DESC, id DESC) WHERE severity <> 'info'`,
		`CREATE INDEX IF NOT EXISTS idx_events_repo_time ON events (repo_full_name, occurred_at DESC) WHERE repo_full_name <> ''`,
		`DROP INDEX IF EXISTS idx_events_payload_gin`,
	}

	for _, stmt := range ddlStatements {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("execute eventstore postgres ddl: %w", err)
		}
	}

	if err := b.ensureMonthlyPartitions(ctx, conn); err != nil {
		return err
	}

	return b.initRollupsState(ctx, conn)
}

func (b *PostgresBackend) ensureMonthlyPartitions(ctx context.Context, execer sqlExecer) error {
	now := time.Now().UTC()
	baseMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for offset := -1; offset <= 2; offset++ {
		m := baseMonth.AddDate(0, offset, 0)
		stmt := monthlyPartitionDDL(m)
		if _, err := execer.ExecContext(ctx, stmt); err != nil {
			// Skip if default partition already holds overlapping data or partition exists.
			lower := strings.ToLower(err.Error())
			if !strings.Contains(lower, "already exists") && !strings.Contains(lower, "overlap") {
				return fmt.Errorf("create monthly partition %s: %w", m.Format("2006_01"), err)
			}
		}
	}
	return nil
}

func (b *PostgresBackend) initRollupsState(ctx context.Context, conn *sql.Conn) error {
	var state string
	err := conn.QueryRowContext(ctx, `SELECT value FROM event_store_meta WHERE key = 'rollups_state'`).Scan(&state)
	if err == nil && state == "ready" {
		b.rollupsReady.Store(true)
		b.rollupWatermark.Store(0)
		return nil
	}

	var hasRows bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events LIMIT 1)`).Scan(&hasRows); err != nil {
		return fmt.Errorf("check events table emptiness: %w", err)
	}
	if !hasRows {
		if _, err := conn.ExecContext(ctx, `INSERT INTO event_store_meta (key, value) VALUES ('rollups_state', 'ready') ON CONFLICT (key) DO UPDATE SET value = 'ready'`); err != nil {
			return fmt.Errorf("mark event_rollups ready: %w", err)
		}
		b.rollupsReady.Store(true)
		b.rollupWatermark.Store(0)
		return nil
	}

	// Non-empty existing table: load or persist a stable watermark and backfill in one background tx.
	var wmRaw string
	wmErr := conn.QueryRowContext(ctx, `SELECT value FROM event_store_meta WHERE key = 'rollups_watermark'`).Scan(&wmRaw)
	var wm time.Time
	if wmErr == nil {
		if parsed, pErr := time.Parse(time.RFC3339Nano, wmRaw); pErr == nil {
			wm = parsed.UTC()
		}
	}
	if wm.IsZero() {
		wm = time.Now().UTC()
		if _, err := conn.ExecContext(ctx, `INSERT INTO event_store_meta (key, value) VALUES ('rollups_watermark', $1) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, wm.Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("persist rollups watermark: %w", err)
		}
	}

	b.rollupWatermark.Store(wm.UnixNano())
	b.backfillOnce.Do(func() {
		b.wg.Add(1)
		go b.runRollupBackfill(wm)
	})
	return nil
}

func (b *PostgresBackend) runRollupBackfill(watermark time.Time) {
	defer b.wg.Done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-b.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	if b.rollupsReady.Load() {
		return
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO event_rollups (bucket_start, category, severity, event_count)
		SELECT date_trunc('minute', occurred_at), category, severity, COUNT(*)::BIGINT
		FROM events
		WHERE occurred_at < $1
		GROUP BY 1, 2, 3
		ON CONFLICT (bucket_start, category, severity)
		DO UPDATE SET event_count = event_rollups.event_count + EXCLUDED.event_count`,
		watermark.UTC(),
	); err != nil {
		return
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO event_store_meta (key, value) VALUES ('rollups_state', 'ready')
		ON CONFLICT (key) DO UPDATE SET value = 'ready'`,
	); err != nil {
		return
	}
	if err := tx.Commit(); err != nil {
		return
	}
	b.rollupsReady.Store(true)
	b.rollupWatermark.Store(0)
}

func monthlyPartitionDDL(monthStart time.Time) string {
	start := time.Date(monthStart.Year(), monthStart.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	partName := fmt.Sprintf("events_%04d_%02d", start.Year(), start.Month())
	return fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s PARTITION OF events FOR VALUES FROM ('%s') TO ('%s')",
		partName,
		start.Format("2006-01-02"),
		end.Format("2006-01-02"),
	)
}

func (b *PostgresBackend) InsertBatch(ctx context.Context, events []domain.Event) error {
	if len(events) == 0 {
		return nil
	}
	const chunkSize = 500
	for start := 0; start < len(events); start += chunkSize {
		end := start + chunkSize
		if end > len(events) {
			end = len(events)
		}
		if err := b.insertChunk(ctx, events[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (b *PostgresBackend) insertChunk(ctx context.Context, chunk []domain.Event) error {
	const cols = 19
	args := make([]any, 0, len(chunk)*cols)
	var sb strings.Builder
	sb.WriteString(`INSERT INTO events (
		id, occurred_at, category, event_type, severity, source,
		actor_type, actor_id, actor_label, resource_type, resource_id,
		correlation_id, repo_full_name, duration_ms, status, message,
		payload, ip_address, schema_version
	) VALUES `)

	for i, ev := range chunk {
		if i > 0 {
			sb.WriteByte(',')
		}
		base := i*cols + 1
		sb.WriteByte('(')
		for c := 0; c < cols; c++ {
			if c > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(base + c))
			if c == 16 {
				sb.WriteString("::jsonb")
			}
		}
		sb.WriteByte(')')

		payloadStr := "{}"
		if len(ev.Payload) > 0 && json.Valid(ev.Payload) {
			payloadStr = string(ev.Payload)
		}
		args = append(args,
			ev.ID, ev.OccurredAt, ev.Category, ev.EventType, ev.Severity, ev.Source,
			ev.ActorType, ev.ActorID, ev.ActorLabel, ev.ResourceType, ev.ResourceID,
			ev.CorrelationID, ev.RepoFullName, ev.DurationMS, ev.Status, ev.Message,
			payloadStr, ev.IPAddress, ev.SchemaVersion,
		)
	}
	sb.WriteString(` ON CONFLICT (occurred_at, id) DO NOTHING`)

	if _, err := b.db.ExecContext(ctx, sb.String(), args...); err != nil {
		return fmt.Errorf("postgres insert events batch: %w", err)
	}

	var skipBeforeNano int64
	if !b.rollupsReady.Load() {
		skipBeforeNano = b.rollupWatermark.Load()
	}
	entries := aggregateRollups(chunk, skipBeforeNano)
	if len(entries) > 0 {
		if err := b.upsertRollups(ctx, entries); err != nil {
			return fmt.Errorf("postgres upsert event rollups: %w", err)
		}
	}
	return nil
}

// aggregateRollups folds events into minute-level (bucket_start, category, severity) counts
// sorted deterministically to prevent PostgreSQL row-lock deadlocks across concurrent flushes.
func aggregateRollups(events []domain.Event, skipBeforeNano int64) []rollupEntry {
	counts := make(map[rollupKey]int64)
	for _, ev := range events {
		if skipBeforeNano > 0 && ev.OccurredAt.UTC().UnixNano() < skipBeforeNano {
			continue
		}
		key := rollupKey{
			bucketStart: ev.OccurredAt.UTC().Truncate(time.Minute),
			category:    ev.Category,
			severity:    ev.Severity,
		}
		counts[key]++
	}
	if len(counts) == 0 {
		return nil
	}
	out := make([]rollupEntry, 0, len(counts))
	for k, c := range counts {
		out = append(out, rollupEntry{key: k, count: c})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].key, out[j].key
		if !a.bucketStart.Equal(b.bucketStart) {
			return a.bucketStart.Before(b.bucketStart)
		}
		if a.category != b.category {
			return a.category < b.category
		}
		return a.severity < b.severity
	})
	return out
}

func (b *PostgresBackend) upsertRollups(ctx context.Context, entries []rollupEntry) error {
	const cols = 4
	args := make([]any, 0, len(entries)*cols)
	var sb strings.Builder
	sb.WriteString(`INSERT INTO event_rollups (bucket_start, category, severity, event_count) VALUES `)
	for i, e := range entries {
		if i > 0 {
			sb.WriteByte(',')
		}
		base := i*cols + 1
		fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d)", base, base+1, base+2, base+3)
		args = append(args, e.key.bucketStart, e.key.category, e.key.severity, e.count)
	}
	sb.WriteString(` ON CONFLICT (bucket_start, category, severity) DO UPDATE SET event_count = event_rollups.event_count + EXCLUDED.event_count`)
	_, err := b.db.ExecContext(ctx, sb.String(), args...)
	return err
}

func canUseRollupCount(filter domain.EventFilter) bool {
	return filter.EventType == "" &&
		filter.ResourceType == "" &&
		filter.ResourceID == "" &&
		filter.CorrelationID == "" &&
		filter.Repo == "" &&
		strings.TrimSpace(filter.Search) == ""
}

func buildPostgresRollupWhere(filter domain.EventFilter) (string, []any) {
	var conds []string
	var args []any
	add := func(clause string, val any) {
		args = append(args, val)
		conds = append(conds, fmt.Sprintf(clause, len(args)))
	}
	if filter.Category != "" {
		add("category = $%d", filter.Category)
	}
	if filter.Severity != "" {
		add("severity = $%d", filter.Severity)
	}
	if filter.Since != nil {
		add("bucket_start >= $%d", filter.Since.UTC().Truncate(time.Minute))
	}
	if filter.Until != nil {
		add("bucket_start <= $%d", filter.Until.UTC().Truncate(time.Minute))
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func buildPostgresWhere(filter domain.EventFilter) (string, []any) {
	var conds []string
	var args []any
	add := func(clause string, val any) {
		args = append(args, val)
		conds = append(conds, fmt.Sprintf(clause, len(args)))
	}
	if filter.Category != "" {
		add("category = $%d", filter.Category)
	}
	if filter.EventType != "" {
		add("event_type = $%d", filter.EventType)
	}
	if filter.Severity != "" {
		add("severity = $%d", filter.Severity)
	}
	if filter.ResourceType != "" {
		add("resource_type = $%d", filter.ResourceType)
	}
	if filter.ResourceID != "" {
		add("resource_id = $%d", filter.ResourceID)
	}
	if filter.CorrelationID != "" {
		add("correlation_id = $%d", filter.CorrelationID)
	}
	if filter.Repo != "" {
		add("repo_full_name = $%d", filter.Repo)
	}
	if filter.Since != nil {
		add("occurred_at >= $%d", filter.Since.UTC())
	}
	if filter.Until != nil {
		add("occurred_at <= $%d", filter.Until.UTC())
	}
	if s := strings.TrimSpace(filter.Search); s != "" {
		escaped := strings.ReplaceAll(s, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `%`, `\%`)
		escaped = strings.ReplaceAll(escaped, `_`, `\_`)
		args = append(args, "%"+escaped+"%")
		n := len(args)
		conds = append(conds, fmt.Sprintf(`(message ILIKE $%d ESCAPE '\' OR event_type ILIKE $%d ESCAPE '\' OR actor_label ILIKE $%d ESCAPE '\' OR resource_id ILIKE $%d ESCAPE '\' OR repo_full_name ILIKE $%d ESCAPE '\')`, n, n, n, n, n))
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func buildPostgresKeysetClause(cur EventCursor, requestedSortDir string, startArgIdx int) (cond string, args []any, orderBy string, reverse bool) {
	op, orderDir, rev := resolveKeysetDirection(cur.Dir, requestedSortDir)
	cond = fmt.Sprintf("(occurred_at, id) %s ($%d, $%d)", op, startArgIdx, startArgIdx+1)
	args = []any{cur.OccurredAt.UTC(), cur.ID}
	orderBy = fmt.Sprintf("occurred_at %s, id %s", orderDir, orderDir)
	return cond, args, orderBy, rev
}

func postgresOrderBy(p domain.PageParams) string {
	allowed := map[string]string{
		"occurred_at":    "occurred_at",
		"category":       "category",
		"event_type":     "event_type",
		"severity":       "severity",
		"resource_type":  "resource_type",
		"duration_ms":    "duration_ms",
		"status":         "status",
		"repo_full_name": "repo_full_name",
	}
	col, ok := allowed[strings.ToLower(strings.TrimSpace(p.SortBy))]
	if !ok {
		return "occurred_at DESC, id DESC"
	}
	dir := "DESC"
	if strings.EqualFold(strings.TrimSpace(p.SortDir), "asc") {
		dir = "ASC"
	}
	if col == "occurred_at" {
		return "occurred_at " + dir + ", id " + dir
	}
	return col + " " + dir + ", occurred_at DESC, id DESC"
}

func (b *PostgresBackend) Query(ctx context.Context, filter domain.EventFilter) ([]domain.Event, int, error) {
	var total int
	if b.rollupsReady.Load() && canUseRollupCount(filter) {
		rWhere, rArgs := buildPostgresRollupWhere(filter)
		if err := b.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(event_count), 0)::BIGINT FROM event_rollups"+rWhere, rArgs...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count postgres event rollups: %w", err)
		}
	} else {
		where, args := buildPostgresWhere(filter)
		countSQL := fmt.Sprintf("SELECT COUNT(*) FROM (SELECT 1 FROM events%s LIMIT %d) sub", where, eventCountSoftCap)
		if err := b.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count postgres events: %w", err)
		}
	}

	if total == 0 {
		return []domain.Event{}, 0, nil
	}

	where, args := buildPostgresWhere(filter)
	limit, offset := clampLimitOffset(filter.PageParams, 50, 200)

	var (
		query     string
		queryArgs []any
		reverse   bool
	)
	if cur, ok := DecodeEventCursor(filter.PageParams.Cursor); ok && isOccurredAtSort(domainSortParams{sortBy: filter.PageParams.SortBy, sortDir: filter.PageParams.SortDir}) {
		kCond, kArgs, kOrder, rev := buildPostgresKeysetClause(cur, filter.PageParams.SortDir, len(args)+1)
		reverse = rev
		kWhere := where
		if kWhere == "" {
			kWhere = " WHERE " + kCond
		} else {
			kWhere += " AND " + kCond
		}
		queryArgs = append(append([]any(nil), args...), kArgs...)
		queryArgs = append(queryArgs, limit)
		limitIdx := len(queryArgs)
		query = fmt.Sprintf(`SELECT
			id, occurred_at, category, event_type, severity, source,
			actor_type, actor_id, actor_label, resource_type, resource_id,
			correlation_id, repo_full_name, duration_ms, status, message,
			payload::text, ip_address, schema_version
			FROM events%s ORDER BY %s LIMIT $%d`,
			kWhere, kOrder, limitIdx,
		)
	} else {
		queryArgs = append(append([]any(nil), args...), limit, offset)
		limitIdx := len(args) + 1
		offsetIdx := len(args) + 2
		query = fmt.Sprintf(`SELECT
			id, occurred_at, category, event_type, severity, source,
			actor_type, actor_id, actor_label, resource_type, resource_id,
			correlation_id, repo_full_name, duration_ms, status, message,
			payload::text, ip_address, schema_version
			FROM events%s ORDER BY %s LIMIT $%d OFFSET $%d`,
			where, postgresOrderBy(filter.PageParams), limitIdx, offsetIdx,
		)
	}

	rows, err := b.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query postgres events: %w", err)
	}
	defer rows.Close()

	items := make([]domain.Event, 0, limit)
	for rows.Next() {
		var ev domain.Event
		var payloadText string
		if err := rows.Scan(
			&ev.ID, &ev.OccurredAt, &ev.Category, &ev.EventType, &ev.Severity, &ev.Source,
			&ev.ActorType, &ev.ActorID, &ev.ActorLabel, &ev.ResourceType, &ev.ResourceID,
			&ev.CorrelationID, &ev.RepoFullName, &ev.DurationMS, &ev.Status, &ev.Message,
			&payloadText, &ev.IPAddress, &ev.SchemaVersion,
		); err != nil {
			return nil, 0, err
		}
		if payloadText == "" {
			payloadText = "{}"
		}
		ev.Payload = json.RawMessage(payloadText)
		items = append(items, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if reverse {
		reverseEvents(items)
	}
	return items, total, nil
}

func (b *PostgresBackend) QueryAgentMetrics(ctx context.Context, agentID uuid.UUID, since time.Time, limit int) ([]domain.AgentMetricPoint, error) {
	if limit <= 0 || limit > 1000 {
		limit = 240
	}
	rows, err := b.db.QueryContext(ctx, `
		SELECT occurred_at, payload::text
		FROM events
		WHERE category = 'agent_metric' AND resource_type = 'agent' AND resource_id = $1 AND occurred_at >= $2
		ORDER BY occurred_at DESC
		LIMIT $3`,
		agentID.String(), since.UTC(), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query postgres agent metrics: %w", err)
	}
	defer rows.Close()

	points := make([]domain.AgentMetricPoint, 0)
	for rows.Next() {
		var ts time.Time
		var raw string
		if err := rows.Scan(&ts, &raw); err != nil {
			return nil, err
		}
		pt := parseMetricPoint(ts, []byte(raw))
		points = append(points, pt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	reverseMetricPoints(points)
	return points, nil
}

func (b *PostgresBackend) GetSummary(ctx context.Context, since time.Time) (*domain.EventSummary, error) {
	now := time.Now().UTC()
	bucketDur := bucketDurationForWindow(since, now)
	bucketSec := int64(bucketDur.Seconds())

	sum := &domain.EventSummary{
		Driver:        "postgres",
		ByCategory:    map[string]int64{},
		BySeverity:    map[string]int64{},
		BucketSeconds: int(bucketSec),
		Timeline:      []domain.EventVolumeBucket{},
	}

	var (
		rows *sql.Rows
		err  error
	)
	if b.rollupsReady.Load() {
		if since.IsZero() {
			rows, err = b.db.QueryContext(ctx, `
				SELECT (FLOOR(EXTRACT(EPOCH FROM bucket_start) / $1)::BIGINT * $1) AS bucket_ts, category, severity, SUM(event_count)::BIGINT AS cnt
				FROM event_rollups
				GROUP BY 1, 2, 3
				ORDER BY 1 ASC`, bucketSec)
		} else {
			rows, err = b.db.QueryContext(ctx, `
				SELECT (FLOOR(EXTRACT(EPOCH FROM bucket_start) / $1)::BIGINT * $1) AS bucket_ts, category, severity, SUM(event_count)::BIGINT AS cnt
				FROM event_rollups
				WHERE bucket_start >= $2
				GROUP BY 1, 2, 3
				ORDER BY 1 ASC`, bucketSec, since.UTC().Truncate(time.Minute))
		}
	} else {
		// Single-pass fallback over events while the initial background rollup backfill runs.
		if since.IsZero() {
			rows, err = b.db.QueryContext(ctx, `
				SELECT (FLOOR(EXTRACT(EPOCH FROM occurred_at) / $1)::BIGINT * $1) AS bucket_ts, category, severity, COUNT(*)::BIGINT AS cnt
				FROM events
				GROUP BY 1, 2, 3
				ORDER BY 1 ASC`, bucketSec)
		} else {
			rows, err = b.db.QueryContext(ctx, `
				SELECT (FLOOR(EXTRACT(EPOCH FROM occurred_at) / $1)::BIGINT * $1) AS bucket_ts, category, severity, COUNT(*)::BIGINT AS cnt
				FROM events
				WHERE occurred_at >= $2
				GROUP BY 1, 2, 3
				ORDER BY 1 ASC`, bucketSec, since.UTC())
		}
	}
	if err != nil {
		return nil, fmt.Errorf("postgres event summary: %w", err)
	}
	defer rows.Close()

	rawTimeline := make(map[int64]map[string]int64)
	for rows.Next() {
		var bucketTS int64
		var cat string
		var sev string
		var cnt int64
		if scanErr := rows.Scan(&bucketTS, &cat, &sev, &cnt); scanErr != nil {
			return nil, scanErr
		}
		sum.TotalEvents += cnt
		sum.ByCategory[cat] += cnt
		sum.BySeverity[sev] += cnt
		if rawTimeline[bucketTS] == nil {
			rawTimeline[bucketTS] = make(map[string]int64)
		}
		rawTimeline[bucketTS][cat] += cnt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sum.Timeline = buildEventTimeline(rawTimeline, since, now, bucketDur)

	return sum, nil
}

func (b *PostgresBackend) Prune(ctx context.Context, opts domain.EventPruneOptions) (int64, error) {
	cat := strings.TrimSpace(opts.Category)
	sev := strings.TrimSpace(opts.Severity)
	hasCat := cat != "" && cat != "all"
	hasSev := sev != "" && sev != "all"

	if opts.All && !hasCat && !hasSev {
		var total int64
		countSQL := "SELECT COUNT(*)::BIGINT FROM events"
		if b.rollupsReady.Load() {
			countSQL = "SELECT COALESCE(SUM(event_count), 0)::BIGINT FROM event_rollups"
		}
		if err := b.db.QueryRowContext(ctx, countSQL).Scan(&total); err != nil {
			return 0, fmt.Errorf("postgres count events before truncate: %w", err)
		}
		if _, err := b.db.ExecContext(ctx, "TRUNCATE TABLE events, event_rollups"); err != nil {
			return 0, fmt.Errorf("postgres truncate events: %w", err)
		}
		_, _ = b.db.ExecContext(ctx, `INSERT INTO event_store_meta (key, value) VALUES ('rollups_state', 'ready') ON CONFLICT (key) DO UPDATE SET value = 'ready'`)
		b.rollupsReady.Store(true)
		b.rollupWatermark.Store(0)
		return total, nil
	}

	var conds []string
	var args []any
	if !opts.All {
		if opts.Before.IsZero() {
			return 0, fmt.Errorf("%w: prune cutoff timestamp is required", domain.ErrValidation)
		}
		args = append(args, opts.Before.UTC())
		conds = append(conds, fmt.Sprintf("occurred_at < $%d", len(args)))
	}
	if hasCat {
		args = append(args, cat)
		conds = append(conds, fmt.Sprintf("category = $%d", len(args)))
	}
	if hasSev {
		args = append(args, sev)
		conds = append(conds, fmt.Sprintf("severity = $%d", len(args)))
	}
	res, err := b.db.ExecContext(ctx, "DELETE FROM events WHERE "+strings.Join(conds, " AND "), args...)
	if err != nil {
		return 0, fmt.Errorf("postgres prune events: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	// Keep event_rollups consistent with pruned rows.
	var rConds []string
	var rArgs []any
	if !opts.All {
		boundary := opts.Before.UTC().Truncate(time.Minute)
		rArgs = append(rArgs, boundary)
		rConds = append(rConds, fmt.Sprintf("bucket_start < $%d", len(rArgs)))
	}
	if hasCat {
		rArgs = append(rArgs, cat)
		rConds = append(rConds, fmt.Sprintf("category = $%d", len(rArgs)))
	}
	if hasSev {
		rArgs = append(rArgs, sev)
		rConds = append(rConds, fmt.Sprintf("severity = $%d", len(rArgs)))
	}
	if len(rConds) > 0 {
		if _, err := b.db.ExecContext(ctx, "DELETE FROM event_rollups WHERE "+strings.Join(rConds, " AND "), rArgs...); err != nil {
			return n, fmt.Errorf("postgres prune event_rollups: %w", err)
		}
	}
	if !opts.All {
		before := opts.Before.UTC()
		boundary := before.Truncate(time.Minute)
		if before.After(boundary) {
			b.refreshRollupMinuteBucket(ctx, boundary)
		}
	}
	return n, nil
}

func (b *PostgresBackend) refreshRollupMinuteBucket(ctx context.Context, bucketStart time.Time) {
	bucketEnd := bucketStart.Add(time.Minute)
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM event_rollups WHERE bucket_start = $1`, bucketStart); err != nil {
		return
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO event_rollups (bucket_start, category, severity, event_count)
		SELECT date_trunc('minute', occurred_at), category, severity, COUNT(*)::BIGINT
		FROM events
		WHERE occurred_at >= $1 AND occurred_at < $2
		GROUP BY 1, 2, 3`,
		bucketStart, bucketEnd,
	); err != nil {
		return
	}
	_ = tx.Commit()
}

func (b *PostgresBackend) PruneExpired(ctx context.Context, retentionDays int) error {
	if retentionDays <= 0 {
		return nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)
	if _, err := b.db.ExecContext(ctx, `DELETE FROM events_default WHERE occurred_at < $1`, cutoff); err != nil {
		return err
	}
	cutoffMonth := fmt.Sprintf("events_%04d_%02d", cutoff.Year(), cutoff.Month())
	rows, err := b.db.QueryContext(ctx, `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'events' AND c.relname ~ '^events_[0-9]{4}_[0-9]{2}$' AND c.relname < $1`,
		cutoffMonth,
	)
	if err != nil {
		return err
	}
	var toDrop []string
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr == nil {
			toDrop = append(toDrop, name)
		}
	}
	rows.Close()
	for _, name := range toDrop {
		if _, err := b.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
			return err
		}
	}
	if _, err := b.db.ExecContext(ctx, `DELETE FROM event_rollups WHERE bucket_start < date_trunc('minute', $1)`, cutoff); err != nil {
		return err
	}
	_ = b.ensureMonthlyPartitions(ctx, b.db)
	return nil
}

func (b *PostgresBackend) Ping(ctx context.Context) error {
	return b.db.PingContext(ctx)
}

func (b *PostgresBackend) Close(ctx context.Context) error {
	b.closeOnce.Do(func() {
		if b.closeCh != nil {
			close(b.closeCh)
		}
	})
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if b.ownsDB && b.db != nil {
		return b.db.Close()
	}
	return nil
}

func parseMetricPoint(ts time.Time, raw []byte) domain.AgentMetricPoint {
	var p struct {
		CPUUsagePercent    float64 `json:"cpu_usage_percent"`
		MemoryUsagePercent float64 `json:"memory_usage_percent"`
		DiskUsagePercent   float64 `json:"disk_usage_percent"`
		MemoryUsedMB       int     `json:"memory_used_mb"`
		ActiveJobs         int     `json:"active_jobs"`
		LoadAvg1           float64 `json:"load_avg_1"`
		CacheHitCount      int64   `json:"cache_hit_count"`
		CacheMissCount     int64   `json:"cache_miss_count"`
		CacheSizeMB        int64   `json:"cache_size_mb"`
		BuildCacheSizeMB   int64   `json:"build_cache_size_mb"`
		RepoCacheSizeMB    int64   `json:"repo_cache_size_mb"`
		DinDCacheSizeMB    int64   `json:"dind_cache_size_mb"`
		DockerImagesMB     int64   `json:"docker_images_mb"`
		CacheHitRate       float64 `json:"cache_hit_rate"`
	}
	_ = json.Unmarshal(raw, &p)
	hitRate := p.CacheHitRate
	if hitRate == 0 && p.CacheHitCount+p.CacheMissCount > 0 {
		hitRate = float64(int((float64(p.CacheHitCount)*100.0/float64(p.CacheHitCount+p.CacheMissCount))*10+0.5)) / 10
	}
	return domain.AgentMetricPoint{
		Timestamp:          ts.UTC(),
		CPUUsagePercent:    p.CPUUsagePercent,
		MemoryUsagePercent: p.MemoryUsagePercent,
		DiskUsagePercent:   p.DiskUsagePercent,
		MemoryUsedMB:       p.MemoryUsedMB,
		ActiveJobs:         p.ActiveJobs,
		LoadAvg1:           p.LoadAvg1,
		CacheHitCount:      p.CacheHitCount,
		CacheMissCount:     p.CacheMissCount,
		CacheSizeMB:        p.CacheSizeMB,
		BuildCacheSizeMB:   p.BuildCacheSizeMB,
		RepoCacheSizeMB:    p.RepoCacheSizeMB,
		DinDCacheSizeMB:    p.DinDCacheSizeMB,
		DockerImagesMB:     p.DockerImagesMB,
		CacheHitRate:       hitRate,
	}
}

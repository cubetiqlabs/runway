package eventstore

import (
	"encoding/base64"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// EventCursor represents an opaque keyset pagination cursor over (occurred_at, id).
type EventCursor struct {
	Dir        string // "next" or "prev"
	OccurredAt time.Time
	ID         uuid.UUID
}

// EncodeEventCursor encodes a keyset cursor as base64url("<dir>:<unixNano>:<uuid>").
func EncodeEventCursor(dir string, occurredAt time.Time, id uuid.UUID) string {
	if (dir != "next" && dir != "prev") || id == uuid.Nil || occurredAt.IsZero() {
		return ""
	}
	raw := dir + ":" + strconv.FormatInt(occurredAt.UTC().UnixNano(), 10) + ":" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeEventCursor strictly parses an opaque keyset cursor produced by EncodeEventCursor.
func DecodeEventCursor(raw string) (EventCursor, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return EventCursor{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return EventCursor{}, false
	}
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 3 {
		return EventCursor{}, false
	}
	dir := parts[0]
	if dir != "next" && dir != "prev" {
		return EventCursor{}, false
	}
	ns, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || ns <= 0 {
		return EventCursor{}, false
	}
	id, err := uuid.Parse(parts[2])
	if err != nil || id == uuid.Nil {
		return EventCursor{}, false
	}
	return EventCursor{
		Dir:        dir,
		OccurredAt: time.Unix(0, ns).UTC(),
		ID:         id,
	}, true
}

func isOccurredAtSort(p domainSortParams) bool {
	s := strings.ToLower(strings.TrimSpace(p.sortBy))
	return s == "" || s == "occurred_at"
}

type domainSortParams struct {
	sortBy  string
	sortDir string
}

// resolveKeysetDirection returns (op, orderDir, reverseResults) for a keyset cursor query.
// requestedDir is "asc" or "desc" (defaults to "desc").
func resolveKeysetDirection(curDir, requestedDir string) (op, orderDir string, reverse bool) {
	isAsc := strings.EqualFold(strings.TrimSpace(requestedDir), "asc")
	if isAsc {
		if curDir == "prev" {
			return "<", "DESC", true
		}
		return ">", "ASC", false
	}
	// Default DESC ordering (newest first).
	if curDir == "prev" {
		return ">", "ASC", true
	}
	return "<", "DESC", false
}

func reverseEvents[T any](items []T) {
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
}

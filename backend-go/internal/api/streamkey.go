package api

import (
	"strconv"
	"strings"
)

// ZeroStreamID is the stream id vq-core gives a stream it analyses from the
// network only (no audio decoder): every such stream has it, so it names none.
const ZeroStreamID = "00000000-0000-0000-0000-000000000000"

// dbKeyPrefix starts the key of a stream that has no id of its own: its
// rtpmon_streams row ("db-123").
const dbKeyPrefix = "db-"

// IsStreamUUID reports whether id names one stream: not empty and not the
// zero UUID.
func IsStreamUUID(id string) bool { return strings.Trim(id, "0-") != "" }

// StreamKey is how the API and the dashboard name a stream: its id, or for a
// network-only stream (zero id) its database row.
func StreamKey(linkID string, dbID int64) string {
	if IsStreamUUID(linkID) || dbID <= 0 {
		return linkID
	}
	return dbKeyPrefix + strconv.FormatInt(dbID, 10)
}

// streamMatch is the WHERE condition (and its argument) selecting the stream a
// key names, on rtpmon_streams joined in the query. The zero id matches no
// stream: it would be all network-only streams at once.
func streamMatch(key string) (string, any) {
	if n, ok := dbKey(key); ok {
		return "rtpmon_streams.stream_id = ?", n
	}
	if !IsStreamUUID(key) {
		return "0", nil
	}
	return "rtpmon_streams.link_id = ?", key
}

func dbKey(key string) (int64, bool) {
	rest, ok := strings.CutPrefix(key, dbKeyPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	return n, err == nil && n > 0
}

// streamArgs prepends the key's argument (if any) to args.
func streamArgs(arg any, args ...any) []any {
	if arg == nil {
		return args
	}
	return append([]any{arg}, args...)
}

// rowStreamKey is the key of the stream of a report row (reportCols).
func rowStreamKey(r Row) string { return StreamKey(getStr(r, "link_id"), getI64(r, "db_stream_id")) }

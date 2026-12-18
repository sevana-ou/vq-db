package api

import (
	"database/sql"
	"strings"

	"github.com/sevana-ou/vq-db/internal/model"
)

// getCallMedia reads the SDP media addresses of a call's peers from its
// latest call-start event; none when none is stored or the database fails.
func getCallMedia(db *sql.DB, callID string) model.CallMedia {
	if db == nil {
		return model.CallMedia{}
	}
	rows, err := queryRows(db, "select caller_rtp, callee_rtp from rtpmon_sip_events"+
		" where call_id = ? and event_type = 1 order by event_timestamp desc, id desc limit 1", callID)
	if err != nil || len(rows) == 0 {
		return model.CallMedia{}
	}
	return model.CallMedia{Caller: SplitAddrs(getStr(rows[0], "caller_rtp")), Callee: SplitAddrs(getStr(rows[0], "callee_rtp"))}
}

// SplitAddrs splits a stored comma-separated address list.
func SplitAddrs(s string) []string {
	var out []string
	for _, a := range strings.Split(s, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

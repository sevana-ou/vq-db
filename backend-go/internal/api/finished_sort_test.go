package api

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/filter"
	"github.com/sevana-ou/vq-db/internal/model"
)

// finishedSortDB holds seven finished streams lnk-0..lnk-6 with durations
// 30, 10, 20, 10, 30, 10, 20 s (ties on purpose) and a large detector report
// each, like real rows (the full-row sort over those reports was the slow
// part GetFinishedStreams now avoids).
func finishedSortDB(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := db.Open("sqlite3", "db=:memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	w := db.NewWriter(conn, "agent_1", "First")
	if err := w.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	report := strings.Repeat("x", 8000)
	for i, d := range []int64{30, 10, 20, 10, 30, 10, 20} {
		sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: uint32(5000 + i), DstIP: "10.0.0.2", DstPort: 6000,
			SSRC: uint32(i + 1), LinkID: fmt.Sprintf("lnk-%d", i)}
		w.OpenStream(sid)
		start := int64(1000 + i*100000)
		w.AddFinal(model.StreamReport{StreamID: sid, StartMs: start, EndMs: start + d*1000,
			SevanaMOS: fptr(4.0 - float64(i)/10), FullReport: true, DetectorReport: report,
			SipCallID: fmt.Sprintf("c%d", i), SipPeerA: fmt.Sprintf("sip:%c@h", 'g'-i), SipPeerB: "sip:b@h"})
	}
	return conn
}

func finishedLinks(t *testing.T, conn *sql.DB, sort string, desc bool, offset, limit int, expr string) []string {
	t.Helper()
	f := filter.NewSearchFilter()
	f.SortField, f.Descending, f.PageOffset, f.MaxCount, f.Expression = sort, desc, offset, limit, expr
	rows, err := GetFinishedStreams(conn, f)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprint(r["link_id"]))
		if len(fmt.Sprint(r["detector_report"])) != 8000 {
			t.Errorf("%v: detector_report not returned whole", r["link_id"])
		}
	}
	return out
}

func TestFinishedStreamsSortAndPaging(t *testing.T) {
	conn := finishedSortDB(t)
	cases := []struct {
		sort string
		desc bool
		want string
	}{
		// Ties break on the row order, in the sort's direction.
		{"duration", true, "lnk-4 lnk-0 lnk-6 lnk-2 lnk-5 lnk-3 lnk-1"},
		{"duration", false, "lnk-1 lnk-3 lnk-5 lnk-2 lnk-6 lnk-0 lnk-4"},
		{"sevana_mos", false, "lnk-6 lnk-5 lnk-4 lnk-3 lnk-2 lnk-1 lnk-0"},
		{"sip_src", false, "lnk-6 lnk-5 lnk-4 lnk-3 lnk-2 lnk-1 lnk-0"},
		{"start_time", true, "lnk-6 lnk-5 lnk-4 lnk-3 lnk-2 lnk-1 lnk-0"},
	}
	for _, c := range cases {
		all := strings.Join(finishedLinks(t, conn, c.sort, c.desc, 0, 50, ""), " ")
		if all != c.want {
			t.Errorf("%s desc=%v: got %q, want %q", c.sort, c.desc, all, c.want)
		}
		// Pages of 3 put together give the same order: no row lost or repeated.
		var paged []string
		for off := 0; off < 9; off += 3 {
			paged = append(paged, finishedLinks(t, conn, c.sort, c.desc, off, 3, "")...)
		}
		if got := strings.Join(paged, " "); got != c.want {
			t.Errorf("%s desc=%v paged: got %q, want %q", c.sort, c.desc, got, c.want)
		}
	}
	// The filter still applies inside the paging subquery.
	if got := strings.Join(finishedLinks(t, conn, "duration", true, 0, 50, "sevana_mos > 3.55"), " "); got != "lnk-4 lnk-0 lnk-2 lnk-3 lnk-1" {
		t.Errorf("filtered: got %q", got)
	}
}

//go:build quicsql

package serve

// Hrana's affected_row_count, end to end on the built-in quicSQL (issue #18):
// a statement with RETURNING reports the rows it changed, and a statement that
// changes no rows (DDL, a SELECT) reports 0, not the count of the statement
// before it. Run with ./build.sh test ./serve.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func TestHranaAffectedRowCount(t *testing.T) {
	base := startQuicSQL(t, Tuning{})
	cases := []struct {
		sql      string
		affected int64
		rows     int
	}{
		{"create table zz (k text primary key, v int)", 0, 0},
		{"insert into zz (k, v) values ('a', 1) on conflict (k) do update set v = v + 1 returning v", 1, 1},
		{"insert into zz (k, v) values ('a', 1) on conflict (k) do update set v = v + 1 returning v", 1, 1},
		{"insert into zz (k, v) values ('b', 1) on conflict (k) do update set v = v + 1", 1, 0},
		{"insert into zz (k, v) values ('c', 1) returning v", 1, 1},
		{"select * from zz", 0, 3},
		{"update zz set v = v + 1 returning k", 3, 3},
		{"delete from zz where k <> 'a' returning k", 2, 2},
		{"with x(k) as (values ('d'), ('e')) insert into zz (k, v) select k, 0 from x", 2, 0},
		{"drop table zz", 0, 0},
	}
	var reqs []any
	for _, c := range cases {
		reqs = append(reqs, map[string]any{"type": "execute", "stmt": map[string]any{"sql": c.sql}})
	}
	reqs = append(reqs, map[string]any{"type": "close"})
	body, _ := json.Marshal(map[string]any{"requests": reqs})
	r, err := http.Post(base+"/v2/pipeline", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", r.StatusCode, b)
	}
	var out struct {
		Results []struct {
			Type     string `json:"type"`
			Response struct {
				Result struct {
					Rows          []json.RawMessage `json:"rows"`
					AffectedCount int64             `json:"affected_row_count"`
				} `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	for i, c := range cases {
		res := out.Results[i]
		if res.Type != "ok" {
			t.Fatalf("%q failed: %s", c.sql, b)
		}
		got := res.Response.Result
		if got.AffectedCount != c.affected || len(got.Rows) != c.rows {
			t.Errorf("%q: affected_row_count %d, %d rows; want %d, %d", c.sql, got.AffectedCount, len(got.Rows), c.affected, c.rows)
		}
	}
}

package pgwire

import (
	"context"
	"testing"
	"time"

	"github.com/machbase/neo-client/v2/api"
)

// benchResult yields n generated rows without allocating them up front.
type benchResult struct {
	fakeResult
	n, pos int
	ts     time.Time
}

func (r *benchResult) Next(ctx context.Context) ([]any, error) {
	if r.pos >= r.n {
		return nil, nil
	}
	r.pos++
	return []any{"tag-0001", r.ts.Add(time.Duration(r.pos) * time.Millisecond), float64(r.pos) * 0.5}, nil
}

func benchmarkSelect(b *testing.B, format int16) {
	const rows = 100_000
	ts := startTestServer(b, func(c *Config) {
		orig := c.Connector
		c.Connector = func(ctx context.Context, user, password string) (DBConn, error) {
			db, err := orig(ctx, user, password)
			if err != nil {
				return nil, err
			}
			db.(*fakeDB).exec = func(sql string) (Result, error) {
				return &benchResult{
					fakeResult: fakeResult{kind: "select", cols: []Column{
						{Name: "NAME", Type: api.SqlTypeString, Size: 40},
						{Name: "TIME", Type: api.SqlTypeDatetime},
						{Name: "VALUE", Type: api.SqlTypeDouble},
					}},
					n:  rows,
					ts: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				}, nil
			}
			return db, nil
		}
	})
	conn := ts.mustConnect(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rr := conn.ExecParams(ctx, "select name, time, value from perf", nil, nil, nil, []int16{format})
		n := 0
		for rr.NextRow() {
			n++
		}
		if _, err := rr.Close(); err != nil {
			b.Fatal(err)
		}
		if n != rows {
			b.Fatalf("rows %d", n)
		}
	}
	b.ReportMetric(float64(rows*b.N)/b.Elapsed().Seconds(), "rows/s")
}

func BenchmarkSelectText(b *testing.B)   { benchmarkSelect(b, 0) }
func BenchmarkSelectBinary(b *testing.B) { benchmarkSelect(b, 1) }

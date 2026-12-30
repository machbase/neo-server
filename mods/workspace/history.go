package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofrs/uuid/v5"
	"github.com/machbase/neo-server/v8/mods/util"
	_ "github.com/mattn/go-sqlite3"
)

// History belongs to the authenticated account. It is not a list of files
// or a system-wide audit log. No result rows, arguments or TQL are stored.
type History struct {
	db    *sql.DB
	Days  int
	Limit int
}

type Execution struct {
	ID       string  `json:"id"`
	ClientID string  `json:"clientId,omitempty"`
	ParentID string  `json:"parentId,omitempty"`
	Tab      string  `json:"boardId"`
	File     string  `json:"file"`
	Database string  `json:"database"`
	Zone     string  `json:"zone"`
	Format   string  `json:"format"`
	SQL      string  `json:"sql"`
	Masked   bool    `json:"masked"`
	Status   string  `json:"status"`
	Error    string  `json:"error,omitempty"`
	Mode     string  `json:"mode"`
	At       int64   `json:"at"`
	Elapsed  float64 `json:"elapsedMs"`
	Rows     *int64  `json:"count,omitempty"`
	Partial  bool    `json:"partial,omitempty"`
	Bytes    int     `json:"bytes"`
	// Offsets in milliseconds on one clock. Not additive stage durations.
	Connected float64 `json:"connectedMs,omitempty"`
	Ready     float64 `json:"readyMs,omitempty"`
	FirstRow  float64 `json:"firstRowMs,omitempty"`
	Finished  float64 `json:"finishedMs,omitempty"`
	HasPlan   bool    `json:"hasPlan,omitempty"`
}

var ErrHistoryDisabled = errors.New("query history is disabled by the operator")

// The caller first obtains a Store to enforce the same private root and
// mount checks as saved documents. SQLite serializes mutations from listeners.
func (s *Store) OpenHistory() (*History, error) {
	days := 14
	if v := strings.TrimSpace(os.Getenv("NEO_QUERY_HISTORY_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 365 {
			return nil, fmt.Errorf("NEO_QUERY_HISTORY_DAYS must be 0 to 365")
		}
		if n == 0 {
			return nil, ErrHistoryDisabled
		}
		days = n
	}
	path := filepath.Join(s.dir, "query-history.sqlite")
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return nil, ErrInvalid
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	// A short lock timeout keeps an unavailable history from blocking SQL.
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "_busy_timeout=500&_secure_delete=on"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	h := &History{db: db, Days: days, Limit: 1000}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS runs (
        id TEXT PRIMARY KEY, owner TEXT NOT NULL, at INTEGER NOT NULL,
        record TEXT NOT NULL, plan TEXT NOT NULL
    );
    CREATE INDEX IF NOT EXISTS account_runs ON runs(owner, at DESC);
    CREATE INDEX IF NOT EXISTS recent_runs ON runs(at DESC);`)
	if err == nil {
		_, err = db.Exec("DELETE FROM runs WHERE at < ?", h.cutoff())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return h, nil
}

func (h *History) Close() error  { return h.db.Close() }
func (h *History) cutoff() int64 { return time.Now().UTC().AddDate(0, 0, -h.Days).UnixMilli() }

func clipped(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

var engineCode = regexp.MustCompile(`^(?:MACHCLI-|MACH-)?ERR-[0-9]+`)

func safeFailure(reason string) string {
	if reason == "" {
		return ""
	}
	code := engineCode.FindString(reason)
	if code != "" {
		reason = strings.TrimLeft(reason[len(code):], ", :")
	}
	msg, _ := util.SQLHistoryText(reason)
	if msg == "" {
		msg = "Statement failed. See the original session for details."
	}
	if code != "" {
		msg = code + ", " + msg
	}
	return clipped(msg, 1024)
}

func safePlan(raw string) string {
	if raw == "" {
		return ""
	}
	// Values from predicates can occur in the tree. Keep numerical engine
	// counters, which are below the first banner, separate from that text.
	var out strings.Builder
	counters := false
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "***") {
			counters = true
		}
		if !counters {
			clean, _ := util.SQLHistoryText(line)
			line = line[:len(line)-len(strings.TrimLeft(line, " \t"))] + clean
		}
		if out.Len()+len(line) > 16384 {
			out.WriteString("…")
			break
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return strings.TrimSpace(out.String())
}

func (h *History) Record(ctx context.Context, user string, e Execution, plan string) error {
	if user == "" {
		return ErrDenied
	}
	if _, err := uuid.FromString(e.ID); err != nil {
		return ErrInvalid
	}
	e.SQL, e.Masked = util.SQLHistoryText(e.SQL)
	if e.SQL == "" {
		if e.Status == "Failed" {
			e.Error = "Statement details not retained."
		}
		plan = ""
	} else {
		e.Error = safeFailure(e.Error)
	}
	if len(e.SQL) > 8192 {
		e.SQL = clipped(e.SQL, 8192)
		e.Masked = true
	}
	plan = safePlan(plan)
	e.HasPlan = plan != ""
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO runs (id, owner, at, record, plan) VALUES (?, ?, ?, ?, ?)", e.ID, user, e.At, string(data), plan); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM runs WHERE at < ?", h.cutoff()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM runs WHERE rowid IN
        (SELECT rowid FROM runs WHERE owner=? ORDER BY at DESC,rowid DESC LIMIT -1 OFFSET ?)`, user, h.Limit); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM runs WHERE rowid IN
        (SELECT rowid FROM runs ORDER BY at DESC,rowid DESC LIMIT -1 OFFSET 10000)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *History) List(ctx context.Context, user string) ([]Execution, error) {
	if user == "" {
		return nil, ErrDenied
	}
	rows, err := h.db.QueryContext(ctx, "SELECT record FROM runs WHERE owner=? AND at>=? ORDER BY at DESC,rowid DESC LIMIT ?", user, h.cutoff(), h.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []Execution{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var item Execution
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		entries = append(entries, item)
	}
	return entries, rows.Err()
}

func (h *History) Plan(ctx context.Context, user, id string) (string, error) {
	if user == "" {
		return "", ErrDenied
	}
	var plan string
	err := h.db.QueryRowContext(ctx, "SELECT plan FROM runs WHERE owner=? AND id=? AND at>=?", user, id, h.cutoff()).Scan(&plan)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrMissing
	}
	return plan, err
}
func (h *History) Clear(ctx context.Context, user string) error {
	if user == "" {
		return ErrDenied
	}
	_, err := h.db.ExecContext(ctx, "DELETE FROM runs WHERE owner=?", user)
	return err
}

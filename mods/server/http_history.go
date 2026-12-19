package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid/v5"
	"github.com/machbase/neo-server/v8/mods/tql"
	"github.com/machbase/neo-server/v8/mods/workspace"
)

const editorHeader = "X-Neo-Editor"
const editorFailure = "workspace-sql-error"

type editorHistory struct {
	mu sync.Mutex
	db *workspace.History
}

func (h *editorHistory) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db != nil {
		_ = h.db.Close()
		h.db = nil
	}
}

func (svr *httpd) openHistory() (*workspace.History, error) {
	h := &svr.history
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.db != nil {
		return h.db, nil
	}
	store, err := svr.privateWorkspace()
	if err != nil {
		return nil, err
	}
	h.db, err = store.OpenHistory()
	return h.db, err
}

// A label correlates the editor tab with the execution. It never supplies
// the owner, SQL text, results, timings or final status.
type editorLabel struct {
	ClientID string `json:"clientId"`
	ParentID string `json:"parentId"`
	Tab      string `json:"boardId"`
	File     string `json:"file"`
	Zone     string `json:"zone"`
	Format   string `json:"format"`
	Database string `json:"database"`
	Take     int64  `json:"take"`
}

func milliseconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// Only the authenticated SQL editor opts in. A missing or read-only preference
// directory must never turn a completed write into a retryable SQL failure.
func (svr *httpd) observeEditor(c *gin.Context) {
	raw := c.GetHeader(editorHeader)
	if raw == "" || len(raw) > 4096 {
		return
	}
	claim, ok := svr.getJwtClaim(c)
	if !ok || claim == nil || claim.Subject == "" {
		return
	}
	decoded, err := url.PathUnescape(raw)
	var label editorLabel
	if err != nil || json.Unmarshal([]byte(decoded), &label) != nil || label.ClientID == "" || len(label.ClientID) > 128 || len(label.Tab) > 128 ||
		len(label.File) > 512 || len(label.Zone) > 80 || len(label.Format) > 128 || len(label.Database) > 256 {
		return
	}
	user := strings.ToUpper(claim.Subject)
	history, err := svr.openHistory()
	if err != nil {
		return
	}
	id, err := uuid.NewV4()
	if err != nil {
		return
	}
	if _, err := uuid.FromString(label.ParentID); err != nil {
		label.ParentID = ""
	}
	started := time.Now()
	entry := workspace.Execution{ID: id.String(), ClientID: label.ClientID, ParentID: label.ParentID, Tab: label.Tab,
		File: label.File, Zone: label.Zone, Format: label.Format, At: started.UnixMilli(), Status: "Completed", Mode: "sql"}
	c.Header("X-Neo-Execution", entry.ID)
	var first atomic.Pointer[tql.SQLObservation]
	parent := c.Request.Context()
	c.Request = c.Request.WithContext(tql.WithSQLObserver(parent, func(m tql.SQLObservation) {
		first.CompareAndSwap(nil, &m)
	}))
	c.Next()
	entry.Elapsed = milliseconds(time.Since(started))
	entry.Bytes = max(0, c.Writer.Size())
	observation := first.Load()
	var plan string
	if observation != nil {
		entry.SQL = observation.SQL
		entry.Database = observation.Database
		if entry.Database == "" {
			entry.Database = label.Database
		}
		if observation.Bridge {
			entry.Database = "Bridge"
		}
		// Include TQL compilation so all offsets use the same request clock.
		elapsed := func(offset time.Duration) float64 {
			if offset <= 0 {
				return 0
			}
			return milliseconds(observation.Started.Sub(started) + offset)
		}
		entry.Connected = elapsed(observation.Connected)
		entry.Ready = elapsed(observation.Ready)
		entry.FirstRow = elapsed(observation.FirstRow)
		entry.Finished = elapsed(observation.Duration)
		if observation.Fetched {
			n := observation.Rows
			if label.Take > 0 && n >= label.Take {
				entry.Partial = true
				n = label.Take
			}
			entry.Rows = &n
		}
		if observation.Err != nil {
			err = observation.Err
		}
		plan = observation.Plan
		if plan != "" {
			entry.Mode = "plan"
		}
	}
	if x, ok := c.Get(editorFailure); ok {
		err, _ = x.(error)
	}
	switch {
	case parent.Err() != nil:
		entry.Status = "Cancelled"
		entry.Error = "Client request cancelled. Check any write before retrying."
	case err != nil:
		entry.Status = "Failed"
		entry.Error = err.Error()
	case c.Writer.Status() >= 400:
		entry.Status = "Failed"
		entry.Error = "Request failed before SQL execution."
	case observation == nil:
		return
	}
	if entry.Status != "Completed" {
		// A stopped/failed result must not be represented as a successful empty set.
		entry.Rows = nil
		entry.Partial = false
	}
	// The request itself may be cancelled. The record remains bounded and
	// is committed before the handler returns, including after Stop.
	save, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
	defer cancel()
	if err := history.Record(save, user, entry, plan); err != nil {
		svr.log.Warnf("SQL history could not save execution %s", entry.ID)
	}
}

func (svr *httpd) workspaceHistory(c *gin.Context) {
	claim, _ := svr.getJwtClaim(c)
	owner := strings.ToUpper(claim.Subject)
	h, err := svr.openHistory()
	if errors.Is(err, workspace.ErrHistoryDisabled) {
		workspaceOK(c, gin.H{"disabled": true})
		return
	}
	if err != nil {
		workspaceError(c, 503, "History storage unavailable. Check the private preference directory and history retention.")
		return
	}
	ctx := c.Request.Context()
	switch {
	case c.Request.Method == http.MethodDelete:
		if err = h.Clear(ctx, owner); err == nil {
			workspaceOK(c, gin.H{"cleared": true})
			return
		}
	case c.Param("id") != "":
		var plan string
		if plan, err = h.Plan(ctx, owner, c.Param("id")); err == nil {
			workspaceOK(c, gin.H{"plan": plan})
			return
		}
		if errors.Is(err, workspace.ErrMissing) {
			workspaceError(c, 404, "Execution not found.")
			return
		}
	default:
		var rows []workspace.Execution
		if rows, err = h.List(ctx, owner); err == nil {
			workspaceOK(c, gin.H{"runs": rows, "days": h.Days, "limit": h.Limit})
			return
		}
	}
	workspaceError(c, 500, "Could not access execution history.")
}

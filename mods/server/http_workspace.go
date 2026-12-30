package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-server/v8/mods/workspace"
)

func (svr *httpd) workspaceRoutes(web *gin.RouterGroup) {
	api := web.Group("/api/workspace")
	api.Use(func(c *gin.Context) {
		claim, ok := svr.getJwtClaim(c)
		if !ok || claim == nil || strings.TrimSpace(claim.Subject) == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"success": false, "reason": "Sign in to use the workspace."})
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 12<<20)
	})
	api.POST("/preview", svr.previewWorkspaceFile)
	api.POST("/export", svr.exportWorkspaceTable)
	api.POST("/import", svr.importWorkspaceRows)
	api.GET("/history", svr.workspaceHistory)
	api.GET("/history/:id", svr.workspaceHistory)
	api.DELETE("/history", svr.workspaceHistory)
	api.GET("/docs", svr.workspaceDocuments)
	api.POST("/docs", svr.workspaceDocuments)
	api.GET("/docs/:id", svr.workspaceDocuments)
	api.PUT("/docs/:id", svr.workspaceDocuments)
	api.DELETE("/docs/:id", svr.workspaceDocuments)
	api.GET("/assistant", svr.workspaceAssistant)
	api.POST("/assistant", svr.workspaceAssistant)
}

func workspaceError(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{"success": false, "reason": message})
}

func workspaceOK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, gin.H{"success": true, "data": data})
}

func workspaceIdent(s string) (string, error) {
	if s == "" || len(s) > 256 || strings.ContainsAny(s, "\\\x00\r\n") {
		return "", errors.New("invalid object name")
	}
	return client.QuoteIdentifier(s), nil
}

func workspaceNames(names []string, join string) (string, error) {
	if len(names) == 0 || len(names) > 1024 {
		return "", errors.New("invalid number of names")
	}
	fields := make([]string, len(names))
	for i, name := range names {
		id, err := workspaceIdent(name)
		if err != nil {
			return "", err
		}
		fields[i] = id
	}
	return strings.Join(fields, join), nil
}

// All data operations run as the signed-in account. Paths are generated
// locally and last only for the duration of one request.
func workspaceTemp() (string, error) {
	dir, err := os.MkdirTemp("", "neo-query-*")
	if err != nil {
		return "", err
	}
	dir = filepath.ToSlash(dir)
	if strings.ContainsAny(dir, "'\\\r\n") {
		os.Remove(dir)
		return "", errors.New("unsupported temporary directory")
	}
	return dir, nil
}

func (svr *httpd) previewWorkspaceFile(c *gin.Context) {
	var input struct {
		CSV    string   `json:"csv"`
		Fields []string `json:"fields"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || len(input.CSV) == 0 || len(input.CSV) > 8<<20 {
		workspaceError(c, 400, "Provide CSV data with a header (up to 8 MiB).")
		return
	}
	projection := "*"
	if len(input.Fields) > 0 {
		var err error
		projection, err = workspaceNames(input.Fields, ",")
		if err != nil {
			workspaceError(c, 400, err.Error())
			return
		}
	}
	dir, err := workspaceTemp()
	if err != nil {
		workspaceError(c, 500, "Temporary storage unavailable.")
		return
	}
	defer os.RemoveAll(dir)
	path := dir + "/preview.csv"
	if err = os.WriteFile(path, []byte(input.CSV), 0600); err != nil {
		workspaceError(c, 500, "Could not stage the preview.")
		return
	}
	claim, _ := svr.getJwtClaim(c)
	q := NewQueryRequest()
	q.ExecUser = claim.Subject
	q.SqlText = fmt.Sprintf("SELECT %s FROM READ('%s', 'format=csv', 'header=true') LIMIT 200", projection, path)
	q.Timeformat = "ns.str"
	var response bytes.Buffer
	if err = q.Execute(c.Request.Context(), &response, &QueryHook{}); err != nil {
		workspaceError(c, 400, strings.ReplaceAll(err.Error(), path, "preview.csv"))
		return
	}
	c.Data(200, "application/json", response.Bytes())
}

type workspaceTable struct {
	Table  []string `json:"table"`
	Fields []string `json:"fields"`
}

func (in workspaceTable) names() (string, string, error) {
	if len(in.Table) != 3 {
		return "", "", errors.New("select a database, owner and table")
	}
	table, err := workspaceNames(in.Table, ".")
	if err != nil {
		return "", "", err
	}
	fields, err := workspaceNames(in.Fields, ",")
	return table, fields, err
}

func (svr *httpd) exportWorkspaceTable(c *gin.Context) {
	var in struct {
		workspaceTable
		Format   string `json:"format"`
		Tag      string `json:"tag"`
		TagField string `json:"tagField"`
	}
	if c.ShouldBindJSON(&in) != nil || (in.Format != "csv" && in.Format != "parquet") {
		workspaceError(c, 400, "Select CSV or Parquet.")
		return
	}
	table, fields, err := in.names()
	if err != nil {
		workspaceError(c, 400, err.Error())
		return
	}
	var args []any
	query := "SELECT " + fields + " FROM " + table
	if in.Tag != "" {
		col, err := workspaceIdent(in.TagField)
		if err != nil {
			workspaceError(c, 400, err.Error())
			return
		}
		query += " WHERE " + col + " = ?"
		args = append(args, in.Tag)
	}
	dir, err := workspaceTemp()
	if err != nil {
		workspaceError(c, 500, "Temporary storage unavailable.")
		return
	}
	defer os.RemoveAll(dir)
	name := "export." + in.Format
	path := dir + "/" + name
	conn, err := svr.getUserSqlConn(c)
	if err != nil {
		workspaceError(c, 503, err.Error())
		return
	}
	_, err = conn.ExecContext(c.Request.Context(), "COPY ("+query+") TO FILE '"+path+"' FORMAT "+strings.ToUpper(in.Format), args...)
	conn.Close()
	if err != nil {
		workspaceError(c, 400, strings.ReplaceAll(err.Error(), path, name))
		return
	}
	c.FileAttachment(path, name)
}

// LOG and TAG inserts cannot be rolled back. Return a status for each input
// row and never repeat an insert after an uncertain connection failure.
func (svr *httpd) importWorkspaceRows(c *gin.Context) {
	var in struct {
		workspaceTable
		Rows [][]any `json:"rows"`
	}
	dec := json.NewDecoder(c.Request.Body)
	dec.UseNumber()
	if dec.Decode(&in) != nil || len(in.Rows) == 0 || len(in.Rows) > 200 {
		workspaceError(c, 400, "Send between 1 and 200 records per batch.")
		return
	}
	table, fields, err := in.names()
	if err != nil {
		workspaceError(c, 400, err.Error())
		return
	}
	for i, row := range in.Rows {
		if len(row) != len(in.Fields) {
			workspaceError(c, 400, "Column count mismatch.")
			return
		}
		args, err := normalizeQueryParams(row)
		if err != nil {
			workspaceError(c, 400, err.Error())
			return
		}
		in.Rows[i] = args
	}
	conn, err := svr.getUserSqlConn(c)
	if err != nil {
		workspaceError(c, 503, err.Error())
		return
	}
	defer conn.Close()
	ctx := c.Request.Context()
	markers := strings.TrimSuffix(strings.Repeat("?,", len(in.Fields)), ",")
	sql := "INSERT INTO " + table + " (" + fields + ") VALUES (" + markers + ")"
	statuses := make([]string, len(in.Rows))
	for i, args := range in.Rows {
		if ctx.Err() != nil {
			return
		}
		if _, err := conn.ExecContext(ctx, sql, args...); err != nil {
			statuses[i] = err.Error()
		}
	}
	workspaceOK(c, gin.H{"errors": statuses})
}

func (svr *httpd) privateWorkspace() (*workspace.Store, error) {
	if svr.authServer == nil || svr.authServer.prefDirPath == "" || svr.serverFs == nil {
		return nil, errors.New("Workspace storage unavailable.")
	}
	root := filepath.Join(svr.authServer.prefDirPath, "workspaces")
	var mounts []string
	for _, m := range svr.serverFs.MountSpecs() {
		mounts = append(mounts, m.Dir)
	}
	return workspace.Open(root, mounts)
}

func (svr *httpd) workspaceDocuments(c *gin.Context) {
	claim, _ := svr.getJwtClaim(c)
	user := strings.ToUpper(claim.Subject)
	id := c.Param("id")
	store, err := svr.privateWorkspace()
	if err != nil {
		workspaceError(c, 503, err.Error())
		return
	}
	var result any
	switch c.Request.Method {
	case http.MethodGet:
		if id == "" {
			result, err = store.List(user)
		} else {
			revision, _ := strconv.Atoi(c.Query("revision"))
			result, err = store.Read(user, id, revision)
		}
	default:
		var command workspace.Command
		if err := c.ShouldBindJSON(&command); err != nil {
			workspaceError(c, 400, "Invalid workspace request.")
			return
		}
		if c.Request.Method == http.MethodDelete {
			err = store.Remove(user, id, command.Expected)
		} else {
			result, err = store.Save(user, id, command, time.Now().UTC())
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, workspace.ErrConflict):
			workspaceError(c, 409, err.Error())
		case errors.Is(err, workspace.ErrDenied):
			workspaceError(c, 403, err.Error())
		case errors.Is(err, workspace.ErrMissing):
			workspaceError(c, 404, err.Error())
		case errors.Is(err, workspace.ErrInvalid):
			workspaceError(c, 400, err.Error())
		default:
			workspaceError(c, 500, "Could not access workspace storage.")
		}
		return
	}
	workspaceOK(c, result)
}

func (svr *httpd) workspaceAssistant(c *gin.Context) {
	a := workspace.ConfiguredAssistant()
	if c.Request.Method == http.MethodGet {
		workspaceOK(c, gin.H{"model": a.Model()})
		return
	}
	var q workspace.Question
	if c.ShouldBindJSON(&q) != nil {
		workspaceError(c, 400, "Check the question and schema.")
		return
	}
	code, err := a.Draft(c.Request.Context(), q)
	if err != nil {
		if errors.Is(err, workspace.ErrInvalid) {
			workspaceError(c, 400, err.Error())
		} else {
			workspaceError(c, 502, err.Error())
		}
		return
	}
	workspaceOK(c, gin.H{"code": code, "model": a.Model()})
}

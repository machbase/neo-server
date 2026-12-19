package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid/v5"
	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/mods/tql"
	"github.com/machbase/neo-server/v8/mods/util"
	"github.com/machbase/neo-server/v8/mods/util/glob"
	"github.com/machbase/neo-server/v8/spi"
)

func (svr *httpd) handleQuery(ctx *gin.Context) {
	tick := time.Now()
	req := NewQueryRequest()
	rsp := &QueryResponse{Success: false, Reason: "not specified"}

	switch ctx.Request.Method {
	case http.MethodPost:
		contentType := ctx.ContentType()
		switch contentType {
		case "application/json":
			if err := req.DecodeJSON(ctx.Request.Body); err != nil {
				rsp.Reason = err.Error()
				rsp.Elapse = time.Since(tick).String()
				ctx.JSON(http.StatusBadRequest, rsp)
				return
			}
		case "application/x-www-form-urlencoded":
			if err := req.DecodePostForm(ctx); err != nil {
				rsp.Reason = err.Error()
				rsp.Elapse = time.Since(tick).String()
				ctx.JSON(http.StatusBadRequest, rsp)
				return
			}
		default:
			rsp.Reason = fmt.Sprintf("unsupported content-type: %s", contentType)
			rsp.Elapse = time.Since(tick).String()
			ctx.JSON(http.StatusUnsupportedMediaType, rsp)
			return
		}
	case http.MethodGet:
		if err := req.DecodeQuery(ctx); err != nil {
			rsp.Reason = err.Error()
			rsp.Elapse = time.Since(tick).String()
			ctx.JSON(http.StatusBadRequest, rsp)
			return
		}
	}
	if execUser, errReason := svr.resolveExecUser(ctx); errReason != "" {
		ctx.JSON(http.StatusUnauthorized, &QueryResponse{Success: false, Reason: errReason})
		return
	} else {
		req.ExecUser = execUser
	}

	// golang json decoder case-insensitive for struct field names,
	// as result, it accepts both "q" and "Q" into req.SqlText
	if svr.cypherAlg != "" && svr.cypherKey != "" && strings.HasPrefix(req.SqlText, "ENC:") {
		cypherQ := strings.TrimPrefix(req.SqlText, "ENC:")
		if sqlText, err := util.DecryptString(cypherQ, svr.cypherAlg, svr.cypherKey, svr.cypherPad); err != nil {
			rsp.Reason = "decrypt sql fail, " + err.Error()
			rsp.Elapse = time.Since(tick).String()
			ctx.JSON(http.StatusBadRequest, rsp)
			return
		} else {
			req.SqlText = sqlText
		}
	}

	statusCode := http.StatusOK
	hook := &QueryHook{
		SetContentType: func(contentType string) {
			ctx.Writer.Header().Set("Content-Type", contentType)
		},
		SetContentEncoding: func(contentEncoding string) {
			ctx.Writer.Header().Set("Content-Encoding", contentEncoding)
		},
		SetStatusCode: func(code int) {
			statusCode = code
		},
		SetUserMessage: func(message string) {
			rsp.Reason = message
		},
	}

	if err := req.Execute(ctx.Request.Context(), ctx.Writer, hook); err != nil {
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(statusCode, rsp)
		return
	}
	// If sql is not SELECT, the response is not written,
	// so we need to write the response here
	// The reason has been set by hook.SetUserMessage
	if !ctx.Writer.Written() {
		rsp.Success = true
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(statusCode, rsp)
	}
}

func (svr *httpd) handleWatchQuery(ctx *gin.Context) {
	tick := time.Now()
	defer func() {
		if r := recover(); r != nil {
			fmt.Println("Watcher panic", r)
		}
	}()

	execUser, errReason := svr.resolveExecUser(ctx)
	if errReason != "" {
		ctx.JSON(http.StatusUnauthorized, &QueryResponse{Success: false, Reason: errReason})
		return
	}
	user := "sys"
	if execUser != "" {
		user = execUser
	}

	var period time.Duration
	if p, err := time.ParseDuration(ctx.Query("period")); err == nil {
		period = p
	}
	if period < 1*time.Second {
		period = 1 * time.Second
	}
	var keepAlive time.Duration
	if p, err := time.ParseDuration(ctx.Query("keep-alive")); err == nil {
		keepAlive = p
	}
	if keepAlive == 0 {
		keepAlive = 30 * time.Second
	}

	var maxRowNum = strInt(ctx.Query("max-rows"), 100)
	var parallelism = strInt(ctx.Query("parallelism"), 3)

	timeformat := strString(ctx.Query("timeformat"), "ns")
	tz := time.UTC
	if timezone := ctx.Query("tz"); timezone != "" {
		tz, _ = util.ParseTimeLocation(timezone, time.UTC)
	}

	watchCtx, cancel := context.WithCancel(ctx.Request.Context())
	defer cancel()
	watch, err := spi.NewWatcher(watchCtx,
		spi.WatcherConfig{
			ConnProvider: func() (*sql.Conn, error) { return svr.connectDatabase(watchCtx, user) },
			TableName:    ctx.Param("table"),
			TagNames:     ctx.QueryArray("tag"),
			Timeformat:   timeformat,
			Timezone:     tz,
			Parallelism:  parallelism,
			ChanSize:     100,
			MaxRowNum:    maxRowNum,
		})
	if err != nil {
		svr.log.Debug("Watcher error", err.Error())
		rsp := QueryResponse{Reason: err.Error(), Elapse: time.Since(tick).String()}
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}
	defer func() {
		cancel()
		watch.Close()
	}()

	ctx.Writer.Header().Set("Content-Type", "text/event-stream")
	ctx.Writer.Header().Set("Cache-Control", "no-cache")
	ctx.Writer.Header().Set("Connection", "keep-alive")

	periodTick := time.NewTicker(period)
	defer periodTick.Stop()
	keepAliveTick := time.NewTicker(keepAlive)
	defer keepAliveTick.Stop()

	lastWriteTime := time.Now()
	svr.log.Infof("%s start period %v, keep-alive %v", watch.String(), period, keepAlive)
	watch.Execute()
	for {
		select {
		case <-keepAliveTick.C:
			if time.Since(lastWriteTime) < keepAlive {
				continue
			}
			ctx.Writer.Write([]byte(": keep-alive\n\n"))
			ctx.Writer.Flush()
			lastWriteTime = time.Now()
		case <-periodTick.C:
			watch.Execute()
		case data := <-watch.C:
			switch v := data.(type) {
			case spi.WatchData:
				b, _ := json.Marshal(v)
				ctx.Writer.Write([]byte("data: "))
				ctx.Writer.Write(b)
				ctx.Writer.Write([]byte("\n\n"))
				ctx.Writer.Flush()
				lastWriteTime = time.Now()
			case error:
				ctx.Writer.Write([]byte(fmt.Sprintf("error: %s\n\n", v.Error())))
				ctx.Writer.Flush()
				lastWriteTime = time.Now()
			}
		case <-watchCtx.Done():
			svr.log.Infof("%s end", watch.String())
			return
		}
	}
}

func (svr *httpd) handleFileQuery(ctx *gin.Context) {
	rsp := &QueryResponse{Success: false, Reason: "not specified"}
	tick := time.Now()

	tableName := ctx.Param("table")
	columnName := ctx.Param("column")
	fileID := ctx.Param("id")
	if len(tableName) == 0 || len(columnName) == 0 || len(fileID) == 0 ||
		strings.ContainsAny(tableName, "; \t\r\n()") ||
		strings.ContainsAny(columnName, "; \t\r\n()") {
		rsp.Reason = "invalid request"
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	uid := uuid.UUID{}
	if err := uid.Parse(fileID); err != nil {
		rsp.Reason = fmt.Sprintf("invalid id, %s", err.Error())
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	uidTs, err := uuid.TimestampFromV6(uid)
	if err != nil {
		rsp.Reason = fmt.Sprintf("bad timestamp id, %s", err.Error())
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	ts, _ := uidTs.Time()

	requestCtx := ctx.Request.Context()
	conn, err := svr.connectDatabase(requestCtx, "sys")
	if err != nil {
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusUnauthorized, rsp)
		return
	}
	defer conn.Close()

	var sqlText string
	var sqlParams []any
	if tableType, err := spi.QueryTableType(requestCtx, conn, tableName); err != nil {
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	} else if tableType == client.TableTypeLog {
		sqlText = fmt.Sprintf("SELECT %s FROM %s WHERE _ARRIVAL_TIME BETWEEN ? and ? and %s->'$.ID' = ?",
			columnName, tableName, columnName)
		sqlParams = append(sqlParams, ts.Add(-2*time.Second).UnixNano())
		sqlParams = append(sqlParams, ts.Add(3*time.Second).UnixNano())
		sqlParams = append(sqlParams, fileID)
	} else if tableType == client.TableTypeTag {
		var desc *spi.TableDescription
		if rs := spi.ShowTable(requestCtx, conn, "MACHBASEDB", "SYS", tableName, false); rs.Err() != nil {
			err = rs.Err()
			rsp.Reason = fmt.Sprintf("fail to get table info '%s', %s", tableName, err.Error())
			rsp.Elapse = time.Since(tick).String()
			ctx.JSON(http.StatusInternalServerError, rsp)
			return
		} else {
			desc = rs.Description
		}
		basetimeColumn := "TIME"
		nameColumn := "NAME"
		tagName := ctx.Query("tag")

		for _, c := range desc.Columns {
			if c.IsBaseTime() {
				basetimeColumn = c.Name
			} else if c.IsTagName() {
				nameColumn = c.Name
			}
		}
		if len(tagName) == 0 || strings.ContainsAny(tagName, "; \t\r\n()") {
			sqlText = fmt.Sprintf("SELECT %s FROM %s WHERE %s BETWEEN ? AND ? AND %s->'$.ID' = ?",
				columnName, tableName, basetimeColumn, columnName)
		} else {
			sqlText = fmt.Sprintf("SELECT %s FROM %s WHERE %s = ? AND %s BETWEEN ? AND ? AND %s->'$.ID' = ?",
				columnName, tableName, nameColumn, basetimeColumn, columnName)
			sqlParams = append(sqlParams, tagName)
		}
		sqlParams = append(sqlParams, ts.Add(-2*time.Second).UnixNano())
		sqlParams = append(sqlParams, ts.Add(3*time.Second).UnixNano())
		sqlParams = append(sqlParams, fileID)
	} else {
		rsp.Reason = fmt.Sprintf("Table '%s' is does not supported for files", tableName)
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusNotFound, rsp)
		return
	}

	row := conn.QueryRowContext(requestCtx, sqlText, sqlParams...)
	if row.Err() != nil {
		rsp.Reason = row.Err().Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	var fileDataStr string
	if err := row.Scan(&fileDataStr); err != nil {
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	fileData := &UserFileData{}
	if err := json.Unmarshal([]byte(fileDataStr), fileData); err != nil {
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	if fileData.ContentType != "" {
		ctx.Header("Content-Type", fileData.ContentType)
	} else {
		ctx.Header("Content-Type", "application/octet-stream")
	}
	if fileData.Filename != "" {
		ctx.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", fileData.Filename))
	} else {
		ctx.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", fileData.Id))
	}
	http.ServeFile(ctx.Writer, ctx.Request, filepath.Join(fileData.StoreDir, fileData.Id))
}

// Get a list of existing tables
//
// @Summary     Get table list
// @Description Get table list
// @Param       name         query string false "table name prefix or glob pattern"
// @Param       showall      query boolean false "show all hidden tables"
// @Success     200  {object}  msg.QueryResponse
// @Failure     500 {object}  msg.QueryResponse
// @Router      /web/api/tables [get]
func (svr *httpd) handleTables(ctx *gin.Context) {
	tick := time.Now()
	nameFilter := strings.ToUpper(ctx.Query("name"))
	nameFilterGlob := false
	showAll := strBool(ctx.Query("showall"), false)

	if nameFilter != "" {
		nameFilterGlob = glob.IsGlob(nameFilter)
	}

	rsp := &QueryResponse{Success: true, Reason: "success"}
	data := &QueryData{
		Columns: []string{"ROWNUM", "DB", "USER", "NAME", "TYPE"},
		Types: []string{
			string(api.DataTypeInt32),  // rownum
			string(api.DataTypeString), // db
			string(api.DataTypeString), // user
			string(api.DataTypeString), // name
			string(api.DataTypeString), // type
		},
	}

	conn, err := svr.getUserSqlConn(ctx)
	if err != nil {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	defer conn.Close()

	rownum := 0
	spi.ListTablesWalk(ctx.Request.Context(), conn, showAll, func(ti *spi.TableInfo, err error) bool {
		if err != nil {
			rsp.Success, rsp.Reason = false, err.Error()
			return false
		}
		if nameFilter != "" {
			if nameFilterGlob {
				matched, err := glob.Match(nameFilter, ti.Name)
				if err != nil {
					rsp.Success, rsp.Reason = false, err.Error()
					return false
				}
				if !matched {
					return true
				}
			} else if !strings.HasPrefix(ti.Name, nameFilter) {
				return true
			}
		}
		rownum++
		data.Rows = append(data.Rows, []any{
			rownum,
			ti.Database,
			ti.User,
			ti.Name,
			ti.Kind(),
		})
		return true
	})

	rsp.Elapse = time.Since(tick).String()
	if rsp.Success {
		rsp.Data = data
		ctx.JSON(http.StatusOK, rsp)
	} else {
		ctx.JSON(http.StatusInternalServerError, rsp)
	}
}

// Get tag names of the given table
//
// @Summary     Get tag list of the table
// @Description Get tag list of the table
// @Param       table         path string true "table name"
// @Param       name          query string false "tag name filter"
// @Success     200  {object}  msg.QueryResponse
// @Failure     500 {object}  msg.QueryResponse
// @Router      /web/api/tables/:table/tags [get]
func (svr *httpd) handleTags(ctx *gin.Context) {
	tick := time.Now()
	table := strings.ToUpper(ctx.Param("table"))
	nameFilter := strings.ToUpper(ctx.Query("name"))

	rsp := &QueryResponse{Success: true, Reason: "success"}
	data := &QueryData{
		Columns: []string{"ROWNUM", "NAME"},
		Types: []string{
			string(api.DataTypeInt32),  // rownum
			string(api.DataTypeString), // name
		},
		Rows: [][]any{},
	}
	rownum := 0

	conn, err := svr.getUserSqlConn(ctx)
	if err != nil {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	defer conn.Close()

	requestCtx := ctx.Request.Context()
	var desc *spi.TableDescription
	if rs := spi.ShowTable(requestCtx, conn, "MACHBASEDB", "SYS", table, false); rs.Err() != nil {
		rsp.Success, rsp.Reason = false, rs.Err().Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	} else {
		desc = rs.Description
	}
	if desc.Type != client.TableTypeTag {
		rsp.Success, rsp.Reason = false, "not a tag table"
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	spi.ListTagsWalk(requestCtx, conn, table, desc.TagNameColumn, func(tag *spi.TagInfo, err error) bool {
		if err != nil {
			rsp.Success, rsp.Reason = false, err.Error()
			return false
		}
		if nameFilter != "" && !strings.HasPrefix(tag.Name, nameFilter) {
			return true
		}
		rownum++
		data.Rows = append(data.Rows, []any{
			rownum,
			tag.Name,
		})
		return requestCtx.Err() == nil
	})

	rsp.Elapse = time.Since(tick).String()
	if rsp.Success {
		rsp.Data = data
		ctx.JSON(http.StatusOK, rsp)
	} else {
		ctx.JSON(http.StatusInternalServerError, rsp)
	}
}

// Get tag stat
//
// @Summary     Get tag stat
// @Description Get tag stat
// @Param       table         path string true "table name"
// @Param       tag           path string true "tag name"
// @Param       timeformat    query string false "timeformat (ns, us, ms, s, timeformat)"
// @Param       tz            query string false "timezone"
// @Success     200  {object}  msg.QueryResponse
// @Failure     500 {object}  msg.QueryResponse
// @Router      /web/api/tables/:table/tags/:tag/stat [get]
func (svr *httpd) handleTagStat(ctx *gin.Context) {
	tick := time.Now()
	rsp := &QueryResponse{Success: true, Reason: "success"}
	table := strings.ToUpper(ctx.Param("table"))
	tag := ctx.Param("tag")
	timeformat := strString(ctx.Query("timeformat"), "ns")
	timeLocation, err := util.ParseTimeLocation(ctx.Query("tz"), time.UTC)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	conn, err := svr.getUserSqlConn(ctx)
	if err != nil {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	defer conn.Close()

	var desc *spi.TableDescription
	if rs := spi.ShowTable(ctx.Request.Context(), conn, "MACHBASEDB", "SYS", table, false); rs.Err() != nil {
		rsp.Success, rsp.Reason = false, rs.Err().Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	} else {
		desc = rs.Description
	}
	if desc.Type != client.TableTypeTag {
		rsp.Success, rsp.Reason = false, "not a tag table"
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	nfo, err := spi.QueryTagStat(ctx.Request.Context(), conn, table, tag)
	if err != nil {
		rsp.Success, rsp.Reason = false, err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
		return
	}

	data := &QueryData{
		Columns: []string{
			"ROWNUM", "NAME", "ROW_COUNT", "MIN_TIME", "MAX_TIME",
			"MIN_VALUE", "MIN_VALUE_TIME", "MAX_VALUE", "MAX_VALUE_TIME", "RECENT_ROW_TIME"},
		Types: []string{
			string(api.DataTypeInt32),    // rownum
			string(api.DataTypeString),   // name
			string(api.DataTypeInt64),    // row_count
			string(api.DataTypeDatetime), // min_time
			string(api.DataTypeDatetime), // max_time
			string(api.DataTypeFloat64),  // min_value
			string(api.DataTypeDatetime), // min_value_time
			string(api.DataTypeFloat64),  // max_value
			string(api.DataTypeDatetime), // max_value_time
			string(api.DataTypeDatetime), // recent_row_time
		},
		Rows: [][]any{},
	}

	timeToJson := func(v time.Time) any {
		switch timeformat {
		case "ns":
			return v.UnixNano()
		case "ms":
			return v.UnixMilli()
		case "us":
			return v.UnixMicro()
		case "s":
			return v.Unix()
		default:
			return v.In(timeLocation).Format(timeformat)
		}
	}

	vs := []any{1, nfo.Name, nfo.RowCount}
	if nfo.MinTime.IsZero() {
		vs = append(vs, nil)
	} else {
		vs = append(vs, timeToJson(nfo.MinTime))
	}
	if nfo.MaxTime.IsZero() {
		vs = append(vs, nil)
	} else {
		vs = append(vs, timeToJson(nfo.MaxTime))
	}
	if nfo.MinValueTime.IsZero() {
		vs = append(vs, nil, nil)
	} else {
		vs = append(vs, nfo.MinValue, timeToJson(nfo.MinValueTime))
	}
	if nfo.MaxValueTime.IsZero() {
		vs = append(vs, nil, nil)
	} else {
		vs = append(vs, nfo.MaxValue, timeToJson(nfo.MaxValueTime))
	}
	if nfo.RecentRowTime.IsZero() {
		vs = append(vs, nil)
	} else {
		vs = append(vs, timeToJson(nfo.RecentRowTime))
	}
	data.Rows = append(data.Rows, vs)

	rsp.Elapse = time.Since(tick).String()
	rsp.Data = data
	ctx.JSON(http.StatusOK, rsp)
}

const TqlHeaderChartType = "X-Chart-Type"
const TqlHeaderChartOutput = "X-Chart-Output"
const TqlHeaderTqlOutput = "X-Tql-Output"
const TqlHeaderConsoleId = "X-Console-Id"

type ConsoleInfo struct {
	consoleId       string
	consoleLogLevel tql.Level
	logLevel        tql.Level
}

func parseConsoleId(ctx *gin.Context) *ConsoleInfo {
	ret := &ConsoleInfo{}
	ret.consoleId = ctx.GetHeader(TqlHeaderConsoleId)
	if fields := util.SplitFields(ret.consoleId, true); len(fields) > 1 {
		ret.consoleId = fields[0]
		for _, field := range fields[1:] {
			kvpair := strings.SplitN(field, "=", 2)
			if len(kvpair) == 2 {
				switch strings.ToLower(kvpair[0]) {
				case "console-log-level":
					ret.consoleLogLevel = tql.ParseLogLevel(kvpair[1])
				case "log-level":
					ret.logLevel = tql.ParseLogLevel(kvpair[1])
				}
			}
		}
	}
	return ret
}

const TQL_SCRIPT_PARAM = "$"
const TQL_TOKEN_PARAM = "$token"

type tqlHTTPHeaderWriter struct {
	writer      gin.ResponseWriter
	task        *tql.Task
	xhtmlAsHTML bool
	applied     bool
}

func (w *tqlHTTPHeaderWriter) Write(p []byte) (int, error) {
	w.applyHeaders()
	return w.writer.Write(p)
}

func (w *tqlHTTPHeaderWriter) applyHeaders() {
	if w.applied || w.task == nil {
		return
	}
	w.applied = true
	contentType := w.task.OutputContentType()
	if w.xhtmlAsHTML && contentType == "application/xhtml+xml" {
		contentType = "text/html"
	}
	header := w.writer.Header()
	header.Set("Content-Type", contentType)
	header.Set("Content-Encoding", w.task.OutputContentEncoding())
	if chart := w.task.OutputChartType(); len(chart) > 0 {
		header.Set(TqlHeaderChartType, chart)
	}
	if headers := w.task.OutputHttpHeaders(); len(headers) > 0 {
		for key, values := range headers {
			for _, value := range values {
				header.Set(key, value)
			}
		}
	}
}

// POST "/tql/tql-exec" accepts the access token in the query parameter
func (svr *httpd) handleTqlQueryExec(ctx *gin.Context) {
	if token := ctx.Query(TQL_TOKEN_PARAM); token != "" {
		ctx.Request.Header.Set("Authorization", "Bearer "+token)
	}
	svr.handleJwtToken(ctx)
	if ctx.IsAborted() {
		return
	}
	svr.handleTqlQuery(ctx)
}

// newTqlRequestTask binds cancellation to the standard request context, not gin.Context.
// Gin resets and pools its context after ServeHTTP returns. A TQL task retains its parent
// context, and Task.Cancel may inspect that parent while unwinding cancellation; passing
// gin.Context here can therefore race with its reset or observe a later request. Capture
// Request.Context in the handler and use that same value for both the task and watcher.
// The returned channel closes after the watcher calls Task.Cancel; tests use it to verify
// cleanup without relying on timing.
func newTqlRequestTask(requestContext context.Context) (*tql.Task, <-chan struct{}) {
	task := tql.NewTaskContext(requestContext)
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		<-requestContext.Done()
		task.Cancel()
	}()
	return task, cancelDone
}

// POST "/tql"
// POST "/tql?$=...."
// GET  "/tql?$=...."
func (svr *httpd) handleTqlQuery(ctx *gin.Context) {
	rsp := &QueryResponse{Success: false, Reason: "not specified"}
	tick := time.Now()

	execUser, errReason := svr.resolveExecUser(ctx)
	if errReason != "" {
		rsp.Reason = errReason
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusUnauthorized, rsp)
		return
	}
	consoleInfo := parseConsoleId(ctx)

	params, err := url.ParseQuery(ctx.Request.URL.RawQuery)
	if err != nil {
		svr.log.Error("tql params error", err.Error())
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}

	var codeReader io.Reader
	var input io.Reader
	var debug = false
	switch ctx.Request.Method {
	case http.MethodPost:
		if script := ctx.Query(TQL_SCRIPT_PARAM); script == "" {
			if debug {
				b, _ := io.ReadAll(ctx.Request.Body)
				fmt.Println("...", string(b), "...")
				codeReader = bytes.NewBuffer(b)
			} else {
				codeReader = ctx.Request.Body
			}
		} else {
			codeReader = bytes.NewBufferString(script)
			if debug {
				fmt.Println("...", script, "...")
			}
			params.Del(TQL_SCRIPT_PARAM)
			params.Del(TQL_TOKEN_PARAM)
			input = ctx.Request.Body
		}
	case http.MethodGet:
		if script := ctx.Query(TQL_SCRIPT_PARAM); script != "" {
			codeReader = bytes.NewBufferString(script)
			params.Del(TQL_SCRIPT_PARAM)
			params.Del(TQL_TOKEN_PARAM)
		} else {
			rsp.Reason = "script not found"
			rsp.Elapse = time.Since(tick).String()
			ctx.JSON(http.StatusBadRequest, rsp)
			return
		}
	default:
		rsp.Reason = "unsupported method"
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusMethodNotAllowed, rsp)
		return
	}

	requestContext := ctx.Request.Context()
	task, _ := newTqlRequestTask(requestContext)
	if svr.serverFs != nil {
		task.SetFileSystem(svr.serverFs)
	}
	task.SetParams(params)
	task.SetInputReader(input)
	task.SetLogWriter(logging.GetLog("anonymous.tql"))
	task.SetConsoleLogLevel(consoleInfo.consoleLogLevel)
	if execUser != "" {
		task.SetConsole(execUser, "", "")
	}
	if execUser != "" && consoleInfo.consoleId != "" {
		if svr.authServer == nil {
			task.SetConsole(execUser, consoleInfo.consoleId, "")
		} else {
			otp := spi.IssueToken()
			task.SetConsole(execUser, consoleInfo.consoleId, "$otp$"+otp)
		}
	}
	headerWriter := &tqlHTTPHeaderWriter{writer: ctx.Writer, task: task}
	task.SetOutputWriterJson(&util.NopCloseWriter{Writer: headerWriter}, true)
	if err := task.Compile(codeReader); err != nil {
		svr.log.Error("tql parse error", err.Error())
		rsp.Reason = err.Error()
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusBadRequest, rsp)
		return
	}
	result := task.Execute()
	if result != nil && result.Err != nil && ctx.GetHeader(editorHeader) != "" {
		ctx.Set(editorFailure, result.Err)
	}
	if result == nil {
		svr.log.Error("tql execute return nil")
		rsp.Reason = "task result is empty"
		rsp.Elapse = time.Since(tick).String()
		ctx.JSON(http.StatusInternalServerError, rsp)
	} else if result.IsDbSink {
		ctx.JSON(http.StatusOK, result)
	} else if !ctx.Writer.Written() {
		// clear headers for the json result
		ctx.Writer.Header().Set("Content-Type", "application/json")
		ctx.Writer.Header().Del("Content-Encoding")
		ctx.Writer.Header().Del(TqlHeaderChartType)
		ctx.JSON(http.StatusOK, result)
	}
}

func handleError(ctx *gin.Context, statusCode int, msg string, tick time.Time) {
	rsp := &QueryResponse{
		Success: false,
		Reason:  msg,
		Elapse:  time.Since(tick).String(),
	}
	ctx.JSON(statusCode, rsp)
}

// tql as RESTful API
//
// GET  "/tql/*path"
// POST "/tql/*path"
func (svr *httpd) handleTqlFile(ctx *gin.Context) {
	tick := time.Now()

	path := ctx.Param("path")
	if !strings.HasSuffix(path, ".tql") {
		// if path starts with /public/ (which means the request is '/db/tql/:path'),
		// redirect to /public/... and try to serve static file,
		// this is for supporting direct access to static files and cgi-bin with .js files
		// in the public directory without specifying .tql suffix
		if strings.HasPrefix(path, "/public/") {
			path = strings.TrimPrefix(path, "/public/")
			ctx.Request.URL.Path = "/public/" + path
			ctx.Redirect(http.StatusFound, "/public/"+path)
			return
		}
		if contentTypeOfFile(path) != "" && ctx.Request.Method == http.MethodGet {
			err := svr.serveWorkspaceFile(ctx, path, true)
			if err == nil {
				return
			}
			logStaticServeError(svr.log, path, err)
		}
		handleError(ctx, http.StatusNotFound, "tql not found", tick)
		return
	}
	execUser, errReason := svr.resolveExecUser(ctx)
	if errReason != "" {
		handleError(ctx, http.StatusUnauthorized, errReason, tick)
		return
	}
	params, err := url.ParseQuery(ctx.Request.URL.RawQuery)
	if err != nil {
		svr.log.Error("tql params error", path, err.Error())
		handleError(ctx, http.StatusBadRequest, err.Error(), tick)
		return
	}

	script, err := svr.tqlLoader.Load(path)
	if err != nil {
		svr.log.Error("tql load fail", path, err.Error())
		handleError(ctx, http.StatusNotFound, err.Error(), tick)
		return
	}

	requestContext := ctx.Request.Context()
	task, _ := newTqlRequestTask(requestContext)
	task.SetConsole(execUser, "", "")
	task.SetInputReader(ctx.Request.Body)
	task.SetParams(params)
	task.SetLogWriter(logging.GetLog(filepath.Base(path)))

	headerWriter := &tqlHTTPHeaderWriter{writer: ctx.Writer, task: task, xhtmlAsHTML: true}

	// Set output writer based on headers
	if ctx.Request.Header.Get(TqlHeaderChartOutput) == "json" || ctx.Request.Header.Get(TqlHeaderTqlOutput) == "json" {
		task.SetOutputWriterJson(&util.NopCloseWriter{Writer: headerWriter}, true)
	} else {
		task.SetOutputWriter(&util.NopCloseWriter{Writer: headerWriter})
	}

	// Compile the script
	if err := task.CompileScript(script); err != nil {
		svr.log.Error("tql parse fail", path, err.Error())
		handleError(ctx, http.StatusInternalServerError, err.Error(), tick)
		return
	}

	// Exeute the task
	result := task.Execute()
	if result == nil {
		svr.log.Error("tql execute return nil")
		handleError(ctx, http.StatusInternalServerError, "task result is empty", tick)
		return
	}

	if result.IsDbSink {
		ctx.JSON(http.StatusOK, result)
		return
	}

	if !ctx.Writer.Written() {
		ctx.JSON(http.StatusOK, result)
	}
}

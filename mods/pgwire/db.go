package pgwire

import (
	"context"
	"errors"
	"strings"

	"github.com/machbase/neo-client/v2/api"
	"github.com/machbase/neo-client/v2/machnet"
)

// Column describes a result column reported by Machbase.
type Column struct {
	Name     string
	Type     api.SqlType
	Size     int
	Scale    int
	ElemType api.SqlType // element type for array columns
	// OID overrides the PG type of columns produced by the listener itself.
	OID uint32
}

// Result is the result of an executed statement.
// Rows must be read with Next until it returns nil, then Close must be called.
type Result interface {
	Columns() []Column
	// Next returns the next row, or nil at the end of the result.
	Next(ctx context.Context) ([]any, error)
	RowsAffected() int64
	// IsSelect reports whether the statement was a query.
	IsSelect() bool
	// IsInsert reports whether the statement was an INSERT.
	IsInsert() bool
	// IsUpdate reports whether the statement was an UPDATE.
	IsUpdate() bool
	// IsDelete reports whether the statement was a DELETE.
	IsDelete() bool
	Close() error
}

// Param describes a statement parameter reported by Machbase Prepare.
// Native 4.0.5 reports unresolved parameters as UNKNOWN.
type Param struct {
	Type      api.SqlType
	Precision int
	Scale     int
}

// BindArg is a parameter value with the Machbase type used to bind it.
// A nil Value binds NULL.
type BindArg struct {
	Type  api.SqlType
	Value any
}

// Prepared is a statement prepared on Machbase without executing it.
type Prepared interface {
	Columns() []Column
	Params() []Param
	// IsSelect reports whether the statement returns rows.
	IsSelect() bool
	// Execute binds args and executes the statement. Several results of the
	// same Prepared may be open at the same time; each must be closed.
	Execute(ctx context.Context, args []BindArg) (Result, error)
	Close() error
}

// QueryCanceler is optional for third-party connectors and older engines.
type QueryCanceler interface {
	SupportsCancel() bool
	Cancel(context.Context) error
}

// DBConn is a dedicated Machbase connection bound to one PG session.
type DBConn interface {
	Exec(ctx context.Context, sql string) (Result, error)
	Prepare(ctx context.Context, sql string) (Prepared, error)
	// Alive reports whether the connection can still be used.
	Alive() bool
	// Append opens an appender that writes rows to the named columns of
	// table with the Machbase append protocol.
	Append(ctx context.Context, table string, columns []string) (Appender, error)
	Close() error
}

// Appender writes rows with the Machbase append protocol. Rows are sent in
// batches; errors reported by the server surface on Close.
type Appender interface {
	// Append queues one row with a value for each column. An error means
	// that the row was rejected, or that the connection failed when the
	// DBConn is no longer alive.
	Append(values []any) error
	// Close flushes the queued rows and returns the numbers of rows that
	// the server stored and rejected.
	Close() (success, fail int64, err error)
}

// Connector opens a dedicated Machbase connection authenticated with the
// given user and password. It returns a *DBError when Machbase rejects the
// login.
type Connector func(ctx context.Context, user, password string) (DBConn, error)

// MachnetConnector returns a Connector that dials the Machbase native port
// with the neo-client machnet API.
func MachnetConnector(host string, port int) Connector {
	return func(ctx context.Context, user, password string) (DBConn, error) {
		env, err := machnet.Initialize()
		if err != nil {
			return nil, err
		}
		conn, err := env.Connect(machnet.ConnConfig{
			Host:     host,
			Port:     port,
			User:     user,
			Password: password,
		})
		if err != nil {
			code, msg := env.Error()
			_ = env.Finalize()
			if msg == "" {
				msg = err.Error()
			}
			return nil, &DBError{Code: code, Message: msg}
		}
		return &machnetConn{env: env, conn: conn}, nil
	}
}

type machnetConn struct {
	env  *machnet.EnvHandle
	conn *machnet.ConnHandle
}

var _ DBConn = (*machnetConn)(nil)

func (c *machnetConn) Exec(ctx context.Context, sql string) (Result, error) {
	stmt, err := c.conn.AllocStmt()
	if err != nil {
		code, msg := c.conn.Error()
		return nil, dbError(code, msg, err)
	}
	if err := stmt.ExecDirect(ctx, sql); err != nil {
		code, msg := stmt.Error()
		_ = stmt.Free()
		return nil, dbError(code, msg, err)
	}
	cols, err := describeColumns(stmt)
	if err != nil {
		_ = stmt.Free()
		return nil, err
	}
	typ, _ := stmt.GetStmtType()
	rows, _ := stmt.RowCount()
	return &machnetResult{stmt: stmt, cols: cols, typ: typ, rows: rows, release: stmt.Free}, nil
}

func describeColumns(stmt *machnet.StmtHandle) ([]Column, error) {
	num, err := stmt.NumResultCol()
	if err != nil {
		return nil, err
	}
	cols := make([]Column, num)
	for i := range cols {
		col := &cols[i]
		if err := stmt.DescribeCol(i, &col.Name, &col.Type, &col.Size, &col.Scale, nil); err != nil {
			return nil, err
		}
		if col.Type.IsArray() {
			var prec int
			if err := stmt.DescribeArrayCol(i, &col.ElemType, &prec); err != nil {
				col.ElemType = col.Type.ElementType()
			}
		}
	}
	return cols, nil
}

func (c *machnetConn) prepareHandle(ctx context.Context, sql string) (*machnet.StmtHandle, error) {
	stmt, err := c.conn.AllocStmt()
	if err != nil {
		code, msg := c.conn.Error()
		return nil, dbError(code, msg, err)
	}
	if err := stmt.Prepare(ctx, sql); err != nil {
		code, msg := stmt.Error()
		_ = stmt.Free()
		return nil, dbError(code, msg, err)
	}
	return stmt, nil
}

func (c *machnetConn) Prepare(ctx context.Context, sql string) (Prepared, error) {
	stmt, err := c.prepareHandle(ctx, sql)
	if err != nil {
		return nil, err
	}
	cols, err := describeColumns(stmt)
	if err != nil {
		_ = stmt.Free()
		return nil, err
	}
	num, err := stmt.NumParam()
	if err != nil {
		_ = stmt.Free()
		return nil, err
	}
	params := make([]Param, num)
	for i := range params {
		d, err := stmt.DescribeParam(i)
		if err != nil {
			_ = stmt.Free()
			return nil, err
		}
		params[i] = Param{Type: d.Type, Precision: d.Precision, Scale: d.Scale}
	}
	typ, _ := stmt.GetStmtType()
	return &machnetPrepared{conn: c, sql: sql, primary: stmt, cols: cols, params: params, typ: typ}, nil
}

// Support is negotiated by the connected engine, including after failover.
func (c *machnetConn) SupportsCancel() bool {
	return c.conn.SupportsCancel()
}

func (c *machnetConn) Cancel(ctx context.Context) error {
	return c.conn.Cancel(ctx)
}

func (c *machnetConn) abort() {
	_ = c.conn.Abort()
}

// Keep catalog capabilities optional for third-party DBConn implementations.
func (c *machnetConn) catalogCapabilities() (bool, bool) {
	return c.conn.SupportsDatabaseMetadata(), c.conn.SupportsCatalogAttributes()
}

func (s *session) catalogCapabilities() (bool, bool) {
	if db, ok := s.db.(interface{ catalogCapabilities() (bool, bool) }); ok {
		return db.catalogCapabilities()
	}
	return false, false
}

// Session SQL and diagnostics are available on native 4.0.5 connections.
func (s *session) nativeSession() bool {
	c, ok := s.db.(*machnetConn)
	return ok && c.conn.SupportsCatalogAttributes()
}

// Keep the engine's calendar calculations in the same zone as the wire.
func (c *machnetConn) setEngineZone(ctx context.Context, zone string) error {
	if !c.conn.SupportsCatalogAttributes() {
		return nil
	}
	// Only validated zone names reach this method.
	if strings.ContainsAny(zone, "'\\") {
		return errors.New("invalid time zone name")
	}
	r, err := c.Exec(ctx, "ALTER SESSION SET TIMEZONE = '"+zone+"'")
	if err != nil {
		return err
	}
	return r.Close()
}

func (c *machnetConn) Alive() bool {
	return c.conn.IsOpen()
}

func (c *machnetConn) Close() error {
	err := c.conn.Disconnect()
	_ = c.env.Finalize()
	return err
}

func (c *machnetConn) Append(ctx context.Context, table string, columns []string) (Appender, error) {
	stmt, err := c.conn.AllocStmt()
	if err != nil {
		code, msg := c.conn.Error()
		return nil, dbError(code, msg, err)
	}
	if err := stmt.AppendOpenColumns(table, columns, 0); err != nil {
		code, msg := stmt.Error()
		_ = stmt.Free()
		return nil, dbError(code, msg, err)
	}
	return &machnetAppender{stmt: stmt, columns: columns}, nil
}

type machnetAppender struct {
	stmt    *machnet.StmtHandle
	columns []string
	closed  bool
}

func (a *machnetAppender) Append(values []any) error {
	return a.stmt.AppendData(nil, a.columns, values, nil)
}

func (a *machnetAppender) Close() (int64, int64, error) {
	if a.closed {
		return 0, 0, nil
	}
	a.closed = true
	success, fail, err := a.stmt.AppendClose()
	if err != nil {
		code, msg := a.stmt.Error()
		err = dbError(code, msg, err)
	}
	_ = a.stmt.Free()
	return success, fail, err
}

// machnetPrepared keeps one native statement handle prepared for reuse.
// When the handle is still in use by an open result (a suspended portal or
// a cursor), Execute prepares an additional handle for the new result,
// because Machbase rejects re-executing a handle whose fetch is in progress.
type machnetPrepared struct {
	conn    *machnetConn
	sql     string
	primary *machnet.StmtHandle
	busy    bool
	closed  bool
	cols    []Column
	params  []Param
	typ     machnet.StmtType
}

var _ Prepared = (*machnetPrepared)(nil)

func (p *machnetPrepared) Columns() []Column { return p.cols }
func (p *machnetPrepared) Params() []Param   { return p.params }
func (p *machnetPrepared) IsSelect() bool    { return p.typ.IsSelect() || len(p.cols) > 0 }

func (p *machnetPrepared) Execute(ctx context.Context, args []BindArg) (Result, error) {
	if p.closed {
		return nil, errors.New("statement is closed")
	}
	stmt := p.primary
	isPrimary := stmt != nil && !p.busy
	if !isPrimary {
		h, err := p.conn.prepareHandle(ctx, p.sql)
		if err != nil {
			return nil, err
		}
		stmt = h
		if p.primary == nil {
			p.primary, isPrimary = h, true
		}
	}
	release := func() error {
		if !isPrimary {
			return stmt.Free()
		}
		p.busy = false
		if p.closed || !stmt.FetchCompleted() {
			p.primary = nil
			return stmt.Free()
		}
		return stmt.ExecuteClean()
	}
	if isPrimary {
		p.busy = true
	}
	for i, a := range args {
		if err := stmt.BindParam(i, a.Type, a.Value); err != nil {
			code, msg := stmt.Error()
			_ = release()
			return nil, dbError(code, msg, err)
		}
	}
	if err := stmt.Execute(ctx); err != nil {
		code, msg := stmt.Error()
		_ = release()
		return nil, dbError(code, msg, err)
	}
	cols := p.cols
	if c, err := describeColumns(stmt); err == nil && len(c) > 0 {
		cols = c
	}
	typ, _ := stmt.GetStmtType()
	rows, _ := stmt.RowCount()
	return &machnetResult{stmt: stmt, cols: cols, typ: typ, rows: rows, release: release}, nil
}

func (p *machnetPrepared) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	if p.primary != nil && !p.busy {
		h := p.primary
		p.primary = nil
		return h.Free()
	}
	return nil
}

type machnetResult struct {
	stmt    *machnet.StmtHandle
	cols    []Column
	typ     machnet.StmtType
	rows    int64
	release func() error
	closed  bool
}

func (r *machnetResult) Columns() []Column   { return r.cols }
func (r *machnetResult) RowsAffected() int64 { return r.rows }
func (r *machnetResult) IsSelect() bool      { return r.typ.IsSelect() || len(r.cols) > 0 }
func (r *machnetResult) IsInsert() bool      { return r.typ.IsInsert() || r.typ.IsInsertSelect() }
func (r *machnetResult) IsUpdate() bool      { return r.typ.IsUpdate() }
func (r *machnetResult) IsDelete() bool      { return r.typ.IsDelete() }

func (r *machnetResult) Next(ctx context.Context) ([]any, error) {
	row, err := r.stmt.Fetch(ctx)
	if err != nil {
		code, msg := r.stmt.Error()
		return nil, dbError(code, msg, err)
	}
	return row, nil
}

func (r *machnetResult) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	return r.release()
}

func dbError(code int, msg string, err error) error {
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if code == 0 && msg == "" {
		return err
	}
	return &DBError{Code: code, Message: strings.TrimSpace(msg)}
}

// isLoginFailure reports whether err means that Machbase rejected the
// user or password.
func isLoginFailure(err error) bool {
	var de *DBError
	if errors.As(err, &de) {
		return de.Code == machbaseLoginNoSuchUserCode || de.Code == machbaseLoginBadPasswordCode
	}
	return false
}

package pgwire

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PostgreSQL version reported to clients (D17). This is fixed per release so
// that drivers select the same code paths; it does not mean that the listener
// implements PostgreSQL SQL.
const (
	PgServerVersion    = "17.12"
	PgServerVersionNum = "170012"
)

const (
	defaultDateStyle     = "ISO, MDY"
	defaultIntervalStyle = "postgres"
	defaultTimeZone      = "UTC"
	encodingUTF8         = "UTF8"
	defaultSearchPath    = `"$user"`
)

// sessionParams holds the run-time parameters that a client can change.
type sessionParams struct {
	applicationName  string
	timeZone         string
	loc              *time.Location
	extraFloatDigits string
	statementTimeout time.Duration
	searchPath       string // empty means defaultSearchPath
	clientMinMsgs    string
}

const defaultClientMinMessages = "notice"

func defaultSessionParams() sessionParams {
	return sessionParams{timeZone: defaultTimeZone, loc: time.UTC, extraFloatDigits: "1",
		clientMinMsgs: defaultClientMinMessages}
}

// messageLevels orders the client_min_messages levels like PostgreSQL.
var messageLevels = map[string]int{
	"debug5": 1, "debug4": 2, "debug3": 3, "debug2": 4, "debug1": 5, "debug": 5,
	"log": 6, "notice": 7, "warning": 8, "error": 9,
}

// noticeAllowed reports whether a notice of severity sev ("NOTICE" or
// "WARNING") passes the client_min_messages filter.
func (p *sessionParams) noticeAllowed(sev string) bool {
	return messageLevels[strings.ToLower(sev)] >= messageLevels[p.clientMinMsgs]
}

// reportedParams lists the parameters sent with ParameterStatus, using the
// same spelling as PostgreSQL.
var reportedParams = []string{
	"application_name",
	"client_encoding",
	"DateStyle",
	"default_transaction_read_only",
	"in_hot_standby",
	"integer_datetimes",
	"IntervalStyle",
	"is_superuser",
	"server_encoding",
	"server_version",
	"session_authorization",
	"standard_conforming_strings",
	"TimeZone",
}

// canonicalParamName returns the ParameterStatus spelling of a parameter name.
func canonicalParamName(name string) string {
	lname := strings.ToLower(name)
	for _, p := range reportedParams {
		if strings.ToLower(p) == lname {
			return p
		}
	}
	return lname
}

// isUTF8Name reports whether name is an accepted spelling of UTF-8. Like
// PostgreSQL, non-alphanumeric characters are ignored, so asyncpg's "'utf-8'"
// is accepted.
func isUTF8Name(name string) bool {
	n := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(name))
	return n == "utf8" || n == "unicode"
}

// setParam validates and applies a run-time parameter. It returns the
// canonical name of the parameter when a ParameterStatus must be reported.
func (p *sessionParams) setParam(name, value string) (string, error) {
	switch strings.ToLower(name) {
	case "client_encoding":
		if !isUTF8Name(value) {
			return "", newError(codeFeatureNotSupported,
				"client_encoding %q is not supported, only UTF8 is supported", value)
		}
		return "client_encoding", nil
	case "application_name":
		p.applicationName = value
		return "application_name", nil
	case "datestyle":
		for _, part := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "iso", "mdy", "us", "default":
			default:
				return "", newError(codeFeatureNotSupported,
					"DateStyle %q is not supported, only %q is supported", value, defaultDateStyle)
			}
		}
		return "DateStyle", nil
	case "timezone":
		loc, err := loadTimeZone(value)
		if err != nil {
			return "", newError(codeInvalidParameterValue,
				"invalid value for parameter \"TimeZone\": %q", value)
		}
		p.timeZone, p.loc = value, loc
		return "TimeZone", nil
	case "intervalstyle":
		if !strings.EqualFold(strings.TrimSpace(value), defaultIntervalStyle) {
			return "", newError(codeFeatureNotSupported,
				"IntervalStyle %q is not supported, only %q is supported", value, defaultIntervalStyle)
		}
		return "IntervalStyle", nil
	case "extra_float_digits":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < -15 || n > 3 {
			return "", newError(codeInvalidParameterValue,
				"invalid value for parameter \"extra_float_digits\": %q", value)
		}
		// Floats are always sent in the shortest exact form, which is what
		// PostgreSQL 12+ produces for any positive extra_float_digits.
		p.extraFloatDigits = strconv.Itoa(n)
		return "", nil
	case "standard_conforming_strings":
		if !isOn(value) {
			return "", newError(codeFeatureNotSupported,
				"standard_conforming_strings must be on")
		}
		return "", nil
	case "statement_timeout":
		d, err := parsePgDuration(value)
		if err != nil || d < 0 {
			return "", newError(codeInvalidParameterValue,
				"invalid value for parameter \"statement_timeout\": %q", value)
		}
		p.statementTimeout = d
		return "", nil
	case "client_min_messages":
		v := strings.ToLower(strings.TrimSpace(value))
		if _, ok := messageLevels[v]; !ok {
			return "", newError(codeInvalidParameterValue,
				"invalid value for parameter \"client_min_messages\": %q", value)
		}
		p.clientMinMsgs = v
		return "", nil
	case "bytea_output":
		// bytea values are always sent in the hex format.
		if !strings.EqualFold(strings.TrimSpace(value), "hex") {
			return "", newError(codeFeatureNotSupported,
				"bytea_output %q is not supported, only \"hex\" is supported", value)
		}
		return "", nil
	case "lock_timeout", "idle_in_transaction_session_timeout":
		// These timeouts are not enforced; only the default (disabled) is accepted.
		if !isZeroDuration(value) {
			return "", newError(codeFeatureNotSupported,
				"parameter %q is not supported, only 0 (disabled) is accepted", strings.ToLower(name))
		}
		return "", nil
	default:
		return "", newError(codeFeatureNotSupported,
			"parameter %q is not supported", name)
	}
}

// parsePgDuration parses a PG time parameter; a bare number is in
// milliseconds, like statement_timeout.
func parsePgDuration(value string) (time.Duration, error) {
	v := strings.ToLower(strings.Trim(strings.TrimSpace(value), "'"))
	unit := time.Millisecond
	for _, u := range []struct {
		suffix string
		d      time.Duration
	}{{"us", time.Microsecond}, {"ms", time.Millisecond}, {"min", time.Minute},
		{"s", time.Second}, {"h", time.Hour}, {"d", 24 * time.Hour}} {
		if n := strings.TrimSpace(strings.TrimSuffix(v, u.suffix)); n != v {
			v, unit = n, u.d
			break
		}
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(f * float64(unit)), nil
}

// formatPgDuration formats d like SHOW statement_timeout does.
func formatPgDuration(d time.Duration) string {
	ms := d.Milliseconds()
	switch {
	case ms == 0:
		return "0"
	case ms%1000 != 0:
		return strconv.FormatInt(ms, 10) + "ms"
	case ms%60000 != 0:
		return strconv.FormatInt(ms/1000, 10) + "s"
	case ms%3600000 != 0:
		return strconv.FormatInt(ms/60000, 10) + "min"
	case ms%86400000 != 0:
		return strconv.FormatInt(ms/3600000, 10) + "h"
	}
	return strconv.FormatInt(ms/86400000, 10) + "d"
}

// isZeroDuration reports whether value is a zero PG duration, e.g. "0",
// "0ms" or "0s".
func isZeroDuration(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	for _, unit := range []string{"us", "ms", "s", "min", "h", "d"} {
		if n := strings.TrimSpace(strings.TrimSuffix(v, unit)); n != v {
			v = n
			break
		}
	}
	f, err := strconv.ParseFloat(v, 64)
	return err == nil && f == 0
}

func isOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "yes", "1":
		return true
	}
	return false
}

func loadTimeZone(name string) (*time.Location, error) {
	n := strings.TrimSpace(name)
	switch strings.ToLower(n) {
	case "utc", "etc/utc", "gmt", "etc/gmt", "z", "zulu", "universal":
		return time.UTC, nil
	case "", "local":
		return nil, fmt.Errorf("invalid time zone %q", name)
	}
	if n[0] == '+' || n[0] == '-' {
		digits := n[1:]
		if len(digits) == 5 && digits[2] == ':' {
			digits = digits[:2] + digits[3:]
		}
		if len(digits) == 2 {
			digits += "00"
		}
		if len(digits) == 4 {
			h, err1 := strconv.Atoi(digits[:2])
			m, err2 := strconv.Atoi(digits[2:])
			if err1 == nil && err2 == nil && h >= 0 && h < 24 && m >= 0 && m < 60 && !strings.ContainsAny(digits, "+-") {
				off := 3600*h + 60*m
				if n[0] == '-' {
					off = -off
				}
				return time.FixedZone(n, off), nil
			}
		}
		return nil, fmt.Errorf("invalid time zone %q", name)
	}
	return time.LoadLocation(n)
}

// paramValue returns the value of a parameter for SHOW and
// current_setting(). ok is false for unknown parameters.
func (s *session) paramValue(name string) (string, bool) {
	switch strings.ToLower(name) {
	case "server_version":
		return PgServerVersion, true
	case "server_version_num":
		return PgServerVersionNum, true
	case "server_encoding", "client_encoding":
		return encodingUTF8, true
	case "application_name":
		return s.params.applicationName, true
	case "datestyle":
		return defaultDateStyle, true
	case "intervalstyle":
		return defaultIntervalStyle, true
	case "timezone":
		return s.params.timeZone, true
	case "integer_datetimes", "standard_conforming_strings":
		return "on", true
	case "extra_float_digits":
		return s.params.extraFloatDigits, true
	case "statement_timeout":
		return formatPgDuration(s.params.statementTimeout), true
	case "search_path":
		if s.params.searchPath == "" {
			return defaultSearchPath, true
		}
		return s.params.searchPath, true
	case "lock_timeout", "idle_in_transaction_session_timeout":
		return "0", true
	case "client_min_messages":
		return s.params.clientMinMsgs, true
	case "bytea_output":
		return "hex", true
	case "transaction_isolation", "transaction isolation level", "default_transaction_isolation":
		return "read committed", true
	case "transaction_read_only", "default_transaction_read_only", "in_hot_standby":
		return "off", true
	case "is_superuser":
		if s.dbUser == "SYS" {
			return "on", true
		}
		return "off", true
	case "session_authorization":
		return s.user, true
	}
	return "", false
}

// showColumnName returns the column label PostgreSQL uses for SHOW name.
func showColumnName(name string) string {
	switch strings.ToLower(name) {
	case "transaction isolation level":
		return "transaction_isolation"
	}
	return strings.ToLower(name)
}

// controlKind identifies statements answered by the listener itself.
type controlKind int

const (
	ctlNone controlKind = iota
	ctlBegin
	ctlCommit
	ctlRollback
	ctlSavepoint
	ctlRelease
	ctlRollbackTo
	ctlSet
	ctlReset
	ctlShow
	ctlSelectValue
	ctlDeallocate
	ctlDiscardAll
	ctlDeclare
	ctlFetch
	ctlMove
	ctlClose
	ctlUnlisten
)

// control is a parsed control statement.
type control struct {
	kind  controlKind
	tag   string
	name  string // savepoint, parameter or statement name
	value string // SET value
	label string // column label for single-value SELECT
	text  string // value for single-value SELECT
	num   *int32 // integer value for single-value SELECT, replaces text
	// cancel is the backend pid of "SELECT pg_cancel_backend(pid)"; the
	// cancel runs when the statement is executed and sets canceled.
	cancel   *uint32
	canceled bool
	// setConfig marks "SELECT set_config(name, value, false)"; the
	// parameter is set when the statement is executed.
	setConfig bool
	more      []control // further items of a multi-value SELECT, e.g. "current_schema(), session_user"
	err       *pgError  // set when the statement is recognized but invalid

	// Cursor statements: DECLARE options, the offset of the query after
	// FOR, and the FETCH/MOVE row count (-1 for ALL).
	binary bool
	hold   bool
	pos    int
	count  int64
}

// tokenMatcher helps match token sequences against keyword patterns.
type tokenMatcher struct {
	toks []token
	pos  int
}

func (m *tokenMatcher) done() bool { return m.pos >= len(m.toks) }

// word consumes the next token if it is one of the given keywords.
func (m *tokenMatcher) word(words ...string) (string, bool) {
	if m.done() || m.toks[m.pos].Kind != tokWord {
		return "", false
	}
	for _, w := range words {
		if m.toks[m.pos].Value == w {
			m.pos++
			return w, true
		}
	}
	return "", false
}

// punct consumes the next token if it is the given punctuation.
func (m *tokenMatcher) punct(p string) bool {
	if m.done() || m.toks[m.pos].Kind != tokPunct || m.toks[m.pos].Value != p {
		return false
	}
	m.pos++
	return true
}

// name consumes an identifier (unquoted names are lower-cased).
func (m *tokenMatcher) name() (string, bool) {
	if m.done() {
		return "", false
	}
	t := m.toks[m.pos]
	if t.Kind == tokWord || t.Kind == tokIdent {
		m.pos++
		return t.Value, true
	}
	return "", false
}

// value consumes a SET value: a list of words, strings or numbers separated by commas.
func (m *tokenMatcher) value() (string, bool) {
	var parts []string
	for {
		if m.done() {
			break
		}
		t := m.toks[m.pos]
		switch t.Kind {
		case tokWord, tokNumber:
			parts = append(parts, t.Raw)
		case tokString, tokIdent:
			parts = append(parts, t.Value)
		case tokPunct:
			if t.Value == "-" || t.Value == "+" {
				if m.pos+1 < len(m.toks) && m.toks[m.pos+1].Kind == tokNumber {
					parts = append(parts, t.Value+m.toks[m.pos+1].Raw)
					m.pos += 2
					goto next
				}
			}
			return "", false
		}
		m.pos++
	next:
		if !m.punct(",") {
			break
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, ", "), true
}

// trimSemicolon removes trailing semicolon tokens.
func trimSemicolon(toks []token) []token {
	for len(toks) > 0 && toks[len(toks)-1].Kind == tokPunct && toks[len(toks)-1].Value == ";" {
		toks = toks[:len(toks)-1]
	}
	return toks
}

// parseControl recognizes the control statements that drivers send and that
// the listener answers without Machbase. Statements are matched exactly after
// normalizing case, whitespace and comments; anything else returns ctlNone
// and is executed by Machbase as it is.
func (s *session) parseControl(toks []token) control {
	toks = trimSemicolon(toks)
	if len(toks) == 0 {
		return control{}
	}
	m := &tokenMatcher{toks: toks}
	first, _ := m.word("begin", "start", "commit", "end", "rollback", "abort",
		"savepoint", "release", "set", "reset", "show", "select", "deallocate", "discard",
		"declare", "fetch", "move", "close", "unlisten", "alter")
	switch first {
	case "begin", "start":
		tag := "BEGIN"
		if first == "start" {
			if _, ok := m.word("transaction"); !ok {
				return control{}
			}
			tag = "START TRANSACTION"
		} else {
			m.word("transaction", "work")
		}
		if err, ok := parseTxModes(m); !ok {
			return control{}
		} else if err != nil {
			return control{kind: ctlBegin, err: err}
		}
		return control{kind: ctlBegin, tag: tag}
	case "commit", "end":
		m.word("transaction", "work")
		if _, ok := m.word("and"); ok {
			return control{kind: ctlCommit, err: newError(codeFeatureNotSupported, "COMMIT AND CHAIN is not supported")}
		}
		if !m.done() {
			return control{}
		}
		return control{kind: ctlCommit, tag: "COMMIT"}
	case "rollback", "abort":
		m.word("transaction", "work")
		if first == "rollback" {
			if _, ok := m.word("to"); ok {
				m.word("savepoint")
				name, ok := m.name()
				if !ok || !m.done() {
					return control{}
				}
				return control{kind: ctlRollbackTo, tag: "ROLLBACK", name: name}
			}
		}
		if _, ok := m.word("and"); ok {
			return control{kind: ctlRollback, err: newError(codeFeatureNotSupported, "ROLLBACK AND CHAIN is not supported")}
		}
		if !m.done() {
			return control{}
		}
		return control{kind: ctlRollback, tag: "ROLLBACK"}
	case "savepoint":
		name, ok := m.name()
		if !ok || !m.done() {
			return control{}
		}
		return control{kind: ctlSavepoint, tag: "SAVEPOINT", name: name}
	case "release":
		m.word("savepoint")
		name, ok := m.name()
		if !ok || !m.done() {
			return control{}
		}
		return control{kind: ctlRelease, tag: "RELEASE", name: name}
	case "alter":
		if !s.nativeSession() {
			return control{}
		}
		if _, ok := m.word("session"); !ok {
			return control{}
		}
		if _, ok := m.word("set"); !ok {
			return control{}
		}
		ctl := parseSet(m)
		if ctl.name != "timezone" && ctl.name != "standard_conforming_strings" {
			return control{}
		}
		ctl.tag = "ALTER SESSION"
		return ctl
	case "set":
		return parseSet(m)
	case "reset":
		if _, ok := m.word("time"); ok {
			if _, ok = m.word("zone"); ok && m.done() {
				return control{kind: ctlReset, tag: "RESET", name: "timezone"}
			}
			return control{}
		}
		if _, ok := m.word("all"); ok && m.done() {
			return control{kind: ctlReset, tag: "RESET", name: "all"}
		}
		name, ok := m.name()
		if !ok || !m.done() {
			return control{}
		}
		return control{kind: ctlReset, tag: "RESET", name: name}
	case "show":
		var words []string
		for !m.done() {
			t := m.toks[m.pos]
			if t.Kind != tokWord && t.Kind != tokIdent {
				return control{}
			}
			words = append(words, t.Value)
			m.pos++
		}
		if len(words) == 0 {
			return control{}
		}
		return control{kind: ctlShow, tag: "SHOW", name: strings.Join(words, " ")}
	case "deallocate":
		m.word("prepare")
		if _, ok := m.word("all"); ok && m.done() {
			return control{kind: ctlDeallocate, tag: "DEALLOCATE ALL", name: ""}
		}
		name, ok := m.name()
		if !ok || !m.done() {
			return control{}
		}
		return control{kind: ctlDeallocate, tag: "DEALLOCATE", name: name}
	case "discard":
		if _, ok := m.word("all"); ok && m.done() {
			return control{kind: ctlDiscardAll, tag: "DISCARD ALL"}
		}
		return control{}
	case "select":
		if ctl, ok := parseSetConfig(m); ok {
			return ctl
		}
		return s.parseSelectValue(m)
	case "declare":
		return parseDeclare(m)
	case "fetch", "move":
		return parseFetch(m, first)
	case "close":
		return parseClose(m)
	case "unlisten":
		// LISTEN is not supported, so there is never anything to stop.
		if !m.punct("*") {
			if _, ok := m.name(); !ok {
				return control{}
			}
		}
		if !m.done() {
			return control{}
		}
		return control{kind: ctlUnlisten, tag: "UNLISTEN"}
	}
	return control{}
}

// parseTxModes consumes BEGIN transaction modes. ok is false when the tokens
// are not a valid mode list; err is set for valid but unsupported modes.
func parseTxModes(m *tokenMatcher) (*pgError, bool) {
	var unsupported *pgError
	for !m.done() {
		switch {
		case m.punct(","):
			continue
		default:
		}
		if _, ok := m.word("isolation"); ok {
			if _, ok := m.word("level"); !ok {
				return nil, false
			}
			lvl, ok := m.word("read", "repeatable", "serializable")
			if !ok {
				return nil, false
			}
			switch lvl {
			case "read":
				if _, ok := m.word("committed", "uncommitted"); !ok {
					return nil, false
				}
			case "repeatable":
				if _, ok := m.word("read"); !ok {
					return nil, false
				}
				unsupported = newError(codeFeatureNotSupported, "isolation level REPEATABLE READ is not supported")
			case "serializable":
				unsupported = newError(codeFeatureNotSupported, "isolation level SERIALIZABLE is not supported")
			}
			continue
		}
		if _, ok := m.word("read"); ok {
			mode, ok := m.word("write", "only")
			if !ok {
				return nil, false
			}
			if mode == "only" {
				unsupported = newError(codeFeatureNotSupported, "READ ONLY transactions are not supported")
			}
			continue
		}
		if _, ok := m.word("not"); ok {
			if _, ok := m.word("deferrable"); !ok {
				return nil, false
			}
			continue
		}
		if _, ok := m.word("deferrable"); ok {
			unsupported = newError(codeFeatureNotSupported, "DEFERRABLE transactions are not supported")
			continue
		}
		return nil, false
	}
	return unsupported, true
}

func parseSet(m *tokenMatcher) control {
	scope, _ := m.word("session", "local")
	var name string
	if _, ok := m.word("time"); ok {
		if _, ok := m.word("zone"); !ok {
			return control{}
		}
		name = "timezone"
	} else if _, ok := m.word("names"); ok {
		name = "client_encoding"
	} else if n, ok := m.name(); ok {
		name = n
		if !m.punct("=") {
			if _, ok := m.word("to"); !ok {
				return control{}
			}
		}
	} else {
		return control{}
	}
	value, ok := m.value()
	if !ok || !m.done() {
		return control{}
	}
	if scope == "local" {
		return control{kind: ctlSet, err: newError(codeFeatureNotSupported, "SET LOCAL is not supported")}
	}
	if strings.EqualFold(value, "default") {
		return control{kind: ctlReset, tag: "SET", name: name}
	}
	return control{kind: ctlSet, tag: "SET", name: name, value: value}
}

// parseSelectValue recognizes the value SELECT statements used by drivers
// during initialization, e.g. "select version()" or DBeaver's
// "SELECT current_schema(),session_user". Every item of the select list must
// be a recognized value.
func (s *session) parseSelectValue(m *tokenMatcher) control {
	parts := splitTopLevel(m.toks[m.pos:], func(t token) bool { return t.Kind == tokPunct && t.Value == "," })
	var ret control
	var failed *control
	for i, part := range parts {
		rest, alias := splitColumnAlias(part)
		ctl := s.matchSelectValue(rest)
		if ctl.kind != ctlSelectValue {
			return control{}
		}
		if ctl.err != nil && failed == nil {
			failed = &ctl
		}
		if alias != "" {
			ctl.label = alias
		}
		if i == 0 {
			ret = ctl
		} else {
			ret.more = append(ret.more, ctl)
		}
	}
	if failed != nil {
		return *failed
	}
	return ret
}

// parseSetConfig recognizes "SELECT set_config('name', 'value', false)",
// optionally restricted with "FROM pg_show_all_settings() WHERE name =
// 'name'" as pgAdmin sends it while connecting. m is positioned after SELECT.
func parseSetConfig(m *tokenMatcher) (control, bool) {
	start := m.pos
	fail := func() (control, bool) { m.pos = start; return control{}, false }
	qualified := func() {
		if m.pos+1 < len(m.toks) && m.toks[m.pos].Kind == tokWord && m.toks[m.pos].Value == "pg_catalog" &&
			m.toks[m.pos+1].Kind == tokPunct && m.toks[m.pos+1].Value == "." {
			m.pos += 2
		}
	}
	str := func() (string, bool) {
		if m.done() || m.toks[m.pos].Kind != tokString {
			return "", false
		}
		m.pos++
		return m.toks[m.pos-1].Value, true
	}
	qualified()
	if _, ok := m.word("set_config"); !ok || !m.punct("(") {
		return fail()
	}
	name, ok := str()
	if !ok || !m.punct(",") {
		return fail()
	}
	value, ok := str()
	if !ok || !m.punct(",") {
		return fail()
	}
	local, ok := m.word("false", "true")
	if !ok || !m.punct(")") {
		return fail()
	}
	label := "set_config"
	if _, ok := m.word("as"); ok {
		if label, ok = m.name(); !ok {
			return fail()
		}
	}
	if _, ok := m.word("from"); ok {
		qualified()
		if _, ok := m.word("pg_show_all_settings"); !ok || !m.punct("(") || !m.punct(")") {
			return fail()
		}
		if _, ok := m.word("where"); !ok {
			return fail()
		}
		if _, ok := m.word("name"); !ok || !m.punct("=") {
			return fail()
		}
		if filter, ok := str(); !ok || !strings.EqualFold(filter, name) {
			return fail()
		}
	}
	if !m.done() {
		return fail()
	}
	if local == "true" {
		return control{kind: ctlSelectValue, err: newError(codeFeatureNotSupported,
			"set_config() with is_local = true is not supported")}, true
	}
	return control{kind: ctlSelectValue, tag: "SELECT 1", label: label, name: name, value: value, setConfig: true}, true
}

// splitColumnAlias removes a trailing "[AS] alias" from the tokens of a
// single-value SELECT list and returns the alias, e.g. "current_schema() AS schema".
func splitColumnAlias(toks []token) ([]token, string) {
	n := len(toks)
	if n < 2 {
		return toks, ""
	}
	last := toks[n-1]
	if last.Kind != tokWord && last.Kind != tokIdent {
		return toks, ""
	}
	prev := toks[n-2]
	if prev.Kind == tokWord && prev.Value == "as" {
		if n < 3 {
			return toks, ""
		}
		return toks[:n-2], last.Value
	}
	// A bare alias may only follow a closing parenthesis, e.g. "version() v";
	// otherwise "current_user" alone would be mistaken for an alias.
	if prev.Kind == tokPunct && prev.Value == ")" {
		return toks[:n-1], last.Value
	}
	return toks, ""
}

func (s *session) matchSelectValue(rest []token) control {
	var sb strings.Builder
	var arg string
	for i, t := range rest {
		switch t.Kind {
		case tokString:
			if arg != "" || i == 0 {
				return control{}
			}
			arg = t.Value
			sb.WriteString("$")
		case tokNumber:
			if arg != "" || i == 0 {
				return control{}
			}
			arg = t.Value
			sb.WriteString("#")
		case tokWord, tokPunct:
			sb.WriteString(t.Value)
		default:
			return control{}
		}
	}
	switch sb.String() {
	case "version()", "pg_catalog.version()":
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "version", text: s.versionString()}
	case "current_schema()", "current_schema", "pg_catalog.current_schema()":
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "current_schema", text: strings.ToLower(s.dbUser)}
	case "current_database()", "current_catalog", "pg_catalog.current_database()":
		label := "current_database"
		if sb.String() == "current_catalog" {
			label = "current_catalog"
		}
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: label, text: s.database}
	case "pg_backend_pid()", "pg_catalog.pg_backend_pid()":
		pid := int32(s.pid)
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "pg_backend_pid", num: &pid}
	case "pg_cancel_backend(#)", "pg_catalog.pg_cancel_backend(#)":
		pid, err := strconv.ParseUint(arg, 10, 32)
		if err != nil {
			return control{}
		}
		p := uint32(pid)
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "pg_cancel_backend", cancel: &p}
	case "pg_advisory_unlock_all()", "pg_catalog.pg_advisory_unlock_all()":
		// Advisory locks do not exist; the function returns void.
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "pg_advisory_unlock_all"}
	case "current_user", "session_user", "user":
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: sb.String(), text: s.user}
	case "current_setting($)", "pg_catalog.current_setting($)":
		v, ok := s.paramValue(arg)
		if !ok {
			return control{kind: ctlSelectValue, err: newError(codeUndefinedObject,
				"unrecognized configuration parameter %q", arg)}
		}
		return control{kind: ctlSelectValue, tag: "SELECT 1", label: "current_setting", text: v}
	}
	return control{}
}

// selectValue returns the columns and values of a value SELECT.
func (c control) selectValue() ([]Column, []any) {
	cols := make([]Column, 0, 1+len(c.more))
	vals := make([]any, 0, 1+len(c.more))
	for _, it := range append([]control{c}, c.more...) {
		if it.cancel != nil {
			cols, vals = append(cols, Column{Name: it.label, OID: oidBool}), append(vals, it.canceled)
			continue
		}
		if it.num != nil {
			cols, vals = append(cols, Column{Name: it.label, OID: oidInt4}), append(vals, *it.num)
			continue
		}
		cols, vals = append(cols, textColumn(it.label)), append(vals, it.text)
	}
	return cols, vals
}

func (s *session) versionString() string {
	ver := s.srv.cfg.ProductVersion
	if ver == "" {
		ver = "unknown"
	}
	return fmt.Sprintf("PostgreSQL %s (Machbase Neo %s)", PgServerVersion, ver)
}

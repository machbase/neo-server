package pgwire

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgproto3"
)

// SQLSTATE codes used by the listener.
const (
	codeWarning                 = "01000"
	codeConnectionFailure       = "08006"
	codeProtocolViolation       = "08P01"
	codeFeatureNotSupported     = "0A000"
	codeInvalidParameterValue   = "22023"
	codeActiveSQLTransaction    = "25001"
	codeNoActiveSQLTransaction  = "25P01"
	codeInFailedSQLTransaction  = "25P02"
	codeInvalidAuthorization    = "28000"
	codeInvalidPassword         = "28P01"
	codeInvalidSavepointSpec    = "3B001"
	codeInvalidCatalogName      = "3D000"
	codeSyntaxError             = "42601"
	codeUndefinedTable          = "42P01"
	codeUndefinedColumn         = "42703"
	codeUndefinedObject         = "42704"
	codeInvalidSQLStatementName = "26000"
	codeDuplicatePreparedStmt   = "42P05"
	codeDuplicateCursor         = "42P03"
	codeInvalidCursorDefinition = "42P11"
	codeConfigLimitExceeded     = "53400"
	codeTooManyConnections      = "53300"
	codeQueryCanceled           = "57014"
	codeAdminShutdown           = "57P01"
	codeIdleSessionTimeout      = "57P05"
	codeIdleInTxTimeout         = "25P03"
	codeInternalError           = "XX000"
	codeDataException           = "22000"
	codeStringDataRightTrunc    = "22001"
	codeBadCopyFileFormat       = "22P04"
	codeDuplicateColumn         = "42701"
	codeProgramLimitExceeded    = "54000"

	severityError   = "ERROR"
	severityFatal   = "FATAL"
	severityWarning = "WARNING"
)

// Machbase error codes that need special handling.
const (
	machbaseLoginNoSuchUserCode    = 2080
	machbaseLoginBadPasswordCode   = 2081
	machbaseQueryCanceledCode      = 3027
	machbaseTxUnsupportedTableCode = 2388
	machbaseSyntaxErrorCode        = 2010
	machbaseTableNotExistCode      = 2025
	machbaseColumnNotFoundCode     = 2056
	machbaseNotSupportedInTxCode   = 2362
)

// pgError is an error that is reported to the client as an ErrorResponse.
type pgError struct {
	Severity string
	Code     string
	Message  string
	Detail   string
	Hint     string
	Where    string
	Position int32
	// Fatal means the session must be terminated after reporting the error.
	Fatal bool
}

func (e *pgError) Error() string {
	return fmt.Sprintf("%s: %s (SQLSTATE %s)", e.Severity, e.Message, e.Code)
}

func (e *pgError) response() *pgproto3.ErrorResponse {
	sev := e.Severity
	if sev == "" {
		sev = severityError
	}
	return &pgproto3.ErrorResponse{
		Severity:            sev,
		SeverityUnlocalized: sev,
		Code:                e.Code,
		Message:             e.Message,
		Detail:              e.Detail,
		Hint:                e.Hint,
		Where:               e.Where,
		Position:            e.Position,
	}
}

func newError(code, format string, args ...any) *pgError {
	return &pgError{Severity: severityError, Code: code, Message: fmt.Sprintf(format, args...)}
}

func newFatal(code, format string, args ...any) *pgError {
	return &pgError{Severity: severityFatal, Code: code, Message: fmt.Sprintf(format, args...), Fatal: true}
}

// DBError is an error reported by the Machbase engine or the native client.
type DBError struct {
	Code    int
	Message string
}

func (e *DBError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("MACH-ERR %d %s", e.Code, e.Message)
	}
	return e.Message
}

// machbaseSQLState maps Machbase error codes to SQLSTATEs.
// Codes that cannot be classified reliably are reported as XX000 and the
// original code is kept in DETAIL.
var machbaseSQLState = map[int]string{
	300: "22007", 1418: "23505", 2035: "42883", 2061: "22012", 2232: "42804", 2233: "22000", 2851: "42P18",
	2024: "42P07", 2058: "42P07", 2082: "42710",
	2085: "42501", 2086: "42501", 2087: "42501", 2827: "42501", 2828: "42501", 2829: "42501", 2830: "42501", 2835: "42501",
	2857: codeActiveSQLTransaction, 2858: codeActiveSQLTransaction, 2859: codeActiveSQLTransaction, 2860: codeConnectionFailure,
	2852: "2201W", 2853: "2201X", 2854: "22015", 2855: "22007", 2856: "22012",
	machbaseQueryCanceledCode:      codeQueryCanceled,
	machbaseTxUnsupportedTableCode: codeFeatureNotSupported,
	machbaseSyntaxErrorCode:        codeSyntaxError,
	machbaseTableNotExistCode:      codeUndefinedTable,
	machbaseColumnNotFoundCode:     codeUndefinedColumn,
}

// toPgError converts an execution error into a pgError.
func toPgError(err error) *pgError {
	if err == nil {
		return nil
	}
	var pe *pgError
	if errors.As(err, &pe) {
		return pe
	}
	var de *DBError
	if errors.As(err, &de) {
		code, ok := machbaseSQLState[de.Code]
		if !ok {
			code = codeInternalError
		}
		msg := strings.TrimSpace(de.Message)
		if msg == "" {
			msg = "Machbase error"
		}
		ret := &pgError{Severity: severityError, Code: code, Message: msg}
		if de.Code != 0 {
			ret.Detail = fmt.Sprintf("Machbase error code %d", de.Code)
		}
		ret.applyNativeDiagnostics()
		return ret
	}
	return newError(codeInternalError, "%s", err.Error())
}

// Only decode a complete engine diagnostic header at the start of the message.
var nativeHeader = regexp.MustCompile(`^\[MACHDIAG1 SQLSTATE=([0-9A-Z]{5})(?: POSITION=([1-9][0-9]{0,9}))?((?: COLUMN=[1-9][0-9]{0,9})?(?: PARAMETER=[1-9][0-9]{0,9})?)\] `)

func (e *pgError) applyNativeDiagnostics() {
	m := nativeHeader.FindStringSubmatch(e.Message)
	if m == nil {
		return
	}
	if m[1] != "HY000" && !strings.HasPrefix(m[1], "00") {
		e.Code = m[1]
	}
	if n, err := strconv.ParseInt(m[2], 10, 32); err == nil {
		e.Position = int32(n)
	}
	e.Detail += m[3]
	e.Message = strings.TrimPrefix(e.Message, m[0])
}

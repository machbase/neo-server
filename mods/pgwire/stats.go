package pgwire

import "sync/atomic"

// Stats is a snapshot of the listener counters. Counters are cumulative
// since the server was created, except ActiveSessions.
type Stats struct {
	ActiveSessions   int64 // authenticated sessions currently open
	Sessions         int64 // sessions that completed authentication
	AuthFailures     int64 // startups rejected with 28P01
	RejectedSessions int64 // startups rejected by the connection limit
	Queries          int64 // Query messages and portal executions
	Rows             int64 // DataRow messages sent
	Errors           int64 // ErrorResponse messages sent, including FATAL
	Canceled         int64 // statements canceled (57014)
	Timeouts         int64 // sessions ended by an idle timeout
}

type stats struct {
	active, sessions, authFailures, rejected atomic.Int64
	queries, rows, errors, canceled          atomic.Int64
	timeouts                                 atomic.Int64
}

// Stats returns the current counters.
func (s *Server) Stats() Stats {
	st := &s.stats
	return Stats{
		ActiveSessions:   st.active.Load(),
		Sessions:         st.sessions.Load(),
		AuthFailures:     st.authFailures.Load(),
		RejectedSessions: st.rejected.Load(),
		Queries:          st.queries.Load(),
		Rows:             st.rows.Load(),
		Errors:           st.errors.Load(),
		Canceled:         st.canceled.Load(),
		Timeouts:         st.timeouts.Load(),
	}
}

func (st *stats) countError(perr *pgError) {
	st.errors.Add(1)
	switch perr.Code {
	case codeInvalidPassword:
		st.authFailures.Add(1)
	case codeTooManyConnections:
		st.rejected.Add(1)
	case codeQueryCanceled:
		st.canceled.Add(1)
	case codeIdleSessionTimeout, codeIdleInTxTimeout:
		st.timeouts.Add(1)
	}
}

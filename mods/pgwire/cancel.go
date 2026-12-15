package pgwire

import (
	"bytes"
	"errors"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

type cancelMode uint8

const (
	cancelUnsupported cancelMode = iota
	cancelNative
	cancelLegacy
)

func supportsNativeCancel(db DBConn) bool {
	c, ok := db.(QueryCanceler)
	return ok && c.SupportsCancel()
}

func (s *session) abortEngine() {
	if db, ok := s.db.(interface{ abort() }); ok {
		db.abort()
	}
}

type frontendPacket struct {
	msg pgproto3.FrontendMessage
	err error
}

// Receive reuses message objects and its read buffer. Keep an independent
// copy for each queued frame, including the byte slices in Bind and CopyData.
func ownFrontend(msg pgproto3.FrontendMessage) pgproto3.FrontendMessage {
	switch m := msg.(type) {
	case *pgproto3.Query:
		v := *m
		return &v
	case *pgproto3.Execute:
		v := *m
		return &v
	case *pgproto3.Describe:
		v := *m
		return &v
	case *pgproto3.Close:
		v := *m
		return &v
	case *pgproto3.CopyData:
		return &pgproto3.CopyData{Data: bytes.Clone(m.Data)}
	case *pgproto3.CopyFail:
		v := *m
		return &v
	case *pgproto3.Parse:
		v := *m
		v.ParameterOIDs = append([]uint32(nil), m.ParameterOIDs...)
		return &v
	case *pgproto3.Bind:
		v := *m
		v.ParameterFormatCodes = append([]int16(nil), m.ParameterFormatCodes...)
		v.ResultFormatCodes = append([]int16(nil), m.ResultFormatCodes...)
		v.Parameters = make([][]byte, len(m.Parameters))
		for i, p := range m.Parameters {
			v.Parameters[i] = bytes.Clone(p)
		}
		return &v
	case *pgproto3.FunctionCall:
		return &pgproto3.FunctionCall{}
	case *pgproto3.PasswordMessage:
		return &pgproto3.PasswordMessage{}
	default:
		return msg // empty Sync, Flush, Terminate and CopyDone
	}
}

func (s *session) readFrontend() {
	defer close(s.readerDone)
	defer close(s.incoming)
	for {
		msg, err := s.be.Receive()
		_, terminate := msg.(*pgproto3.Terminate)
		if err == nil {
			msg = ownFrontend(msg)
		}
		// Terminate is processed in order, after the messages queued before it,
		// as PostgreSQL does. Only a lost client invalidates the backend.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || isPeerFailure(err) {
			if !s.stopping.Load() {
				// EOF can precede the queued Query being dispatched. Invalidate
				// the backend even when there is not yet a running request.
				s.cancelAndAbort()
			}
		}
		select {
		case <-s.readerStop:
			return
		case s.incoming <- frontendPacket{msg, err}:
		}
		if err != nil || terminate {
			return
		}
	}
}

func (s *session) cancelAndAbort() {
	if seq := s.activeSeq.Load(); seq != 0 {
		timer := time.AfterFunc(cancelTimeout, s.abortEngine)
		s.cancelGeneration(seq)
		timer.Stop()
	}
	s.abortEngine()
}

func isPeerFailure(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && !ne.Timeout()
}

func (s *session) receiveFrontend() (pgproto3.FrontendMessage, error) {
	p, ok := <-s.incoming
	// The reader runs ahead. An idle deadline must not expire during execution.
	if s.waitingQuery && !s.stopping.Load() {
		s.conn.SetReadDeadline(time.Time{})
	}
	if !ok {
		return nil, io.EOF
	}
	return p.msg, p.err
}

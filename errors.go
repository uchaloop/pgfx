package pgfx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/puddle/v2"
)

type leafKind uint8

const (
	leafOther leafKind = iota
	leafDecode
	leafServer
	leafCanceled
	leafDeadline
	leafTLS
	leafClosed
	leafNetwork
	leafRole
	leafBreakerOpen
)

// ErrBreakerOpen reports a connection whose breaker refuses new operations.
// IsUnavailable treats it as unavailability, so ReadWithFallback moves past
// such a database.
var ErrBreakerOpen = errors.New("connection breaker is open")

// ErrNoPool reports an empty fallback list.
var ErrNoPool = errors.New("missing pool")

type errorLeaf struct {
	kind      leafKind
	code      string
	isConnect bool
}

// IsUnavailable reports whether another pool may serve the same read.
// It recognizes connection, TLS and authentication failures, pgconn role
// and read-only mode mismatches, closed connections and ErrBreakerOpen.
// It also recognizes connection exceptions listed by pgerrcode and SQLSTATE
// 28000, 28P01, 3D000, 53300 and 57P01-57P04.
// Cancellation, statement errors, pgx.ScanArgError and timeouts do not qualify,
// except for deadlines reached while connecting. Every part of a joined
// error must qualify.
//
// Classification follows wrapped causes. A local encoding or callback error
// that wraps io.EOF, io.ErrUnexpectedEOF or net.ErrClosed can look like a
// lost connection. Use a distinct application error for invalid local input.
func IsUnavailable(err error) bool {
	_, isUnavailable := classifyError(err)

	return isUnavailable
}

func classifyError(err error) (outcome, bool) {
	if err == nil {
		return outcomeSuccess, false
	}

	var isCanceled, isFailure, isServer bool

	isUnavailable := true

	walkError(err, false, func(leaf errorLeaf) {
		isLeafDown := isLeafUnavailable(leaf)
		isUnavailable = isUnavailable && isLeafDown

		switch leaf.kind {
		case leafCanceled:
			isCanceled = true
		case leafDeadline, leafTLS, leafClosed, leafNetwork, leafRole:
			isFailure = true
		case leafServer:
			if isLeafDown || leaf.code == pgerrcode.QueryCanceled {
				isFailure = true
			} else {
				isServer = true
			}
		case leafOther:
			isFailure = isFailure || leaf.isConnect
		}
	})

	switch {
	case isCanceled:
		return outcomeNeutral, isUnavailable
	case isFailure:
		return outcomeFailure, isUnavailable
	case isServer:
		return outcomeSuccess, isUnavailable
	default:
		return outcomeNeutral, isUnavailable
	}
}

// AsPgError returns the first *pgconn.PgError found by errors.AsType, or nil.
// Wrapping and errors.Join are supported; joined errors follow errors.AsType order.
// The returned pointer is borrowed from the original error, not copied.
func AsPgError(err error) *pgconn.PgError {
	pgErr, _ := errors.AsType[*pgconn.PgError](err)

	return pgErr
}

// SQLState returns the first PostgreSQL error's SQLSTATE, or an empty string.
// It does not parse error messages or replace the original error.
func SQLState(err error) string {
	if pgErr := AsPgError(err); pgErr != nil {
		return pgErr.SQLState()
	}

	return ""
}

// IsConstraint reports whether the first PostgreSQL error matches both code
// and name exactly. Both must be nonempty. Constraint names are not globally
// unique; use this only when the query's table/schema is known, or inspect
// AsPgError for that additional context. It does not establish retry safety.
func IsConstraint(err error, code, name string) bool {
	if len(code) == 0 || len(name) == 0 {
		return false
	}

	pgErr := AsPgError(err)

	return pgErr != nil && pgErr.Code == code && pgErr.ConstraintName == name
}

func isUnavailableState(code string) bool {
	if pgerrcode.IsConnectionException(code) {
		return true
	}

	switch code {
	case pgerrcode.InvalidAuthorizationSpecification, pgerrcode.InvalidPassword,
		pgerrcode.InvalidCatalogName, pgerrcode.TooManyConnections,
		pgerrcode.AdminShutdown, pgerrcode.CrashShutdown,
		pgerrcode.CannotConnectNow, pgerrcode.DatabaseDropped:
		return true
	}

	return false
}

func walkError(err error, isConnect bool, visit func(errorLeaf)) {
	if err == nil {
		visit(errorLeaf{kind: leafOther})

		return
	}

	switch err.(type) {
	case pgx.ScanArgError, *pgx.ScanArgError:
		visit(errorLeaf{kind: leafDecode})

		return
	case *connectHookError:
		isConnect = false
	case *pgconn.ConnectError:
		isConnect = true
	}

	if state, ok := err.(interface{ SQLState() string }); ok {
		visit(errorLeaf{kind: leafServer, code: state.SQLState(), isConnect: isConnect})

		return
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			visit(errorLeaf{kind: leafOther, isConnect: isConnect})

			return
		}

		for _, errChild := range children {
			walkError(errChild, isConnect, visit)
		}

		return
	}

	switch err {
	case pgconn.ErrPrimaryConnection, pgconn.ErrStandbyConnection,
		pgconn.ErrReadOnlyConnection, pgconn.ErrReadWriteConnection:
		visit(errorLeaf{kind: leafRole})

		return
	case pgx.ErrNoRows, pgx.ErrTooManyRows:
		visit(errorLeaf{kind: leafServer})

		return
	case context.DeadlineExceeded:
		visit(errorLeaf{kind: leafDeadline, isConnect: isConnect})

		return
	}

	switch err.(type) {
	case *tls.CertificateVerificationError, tls.RecordHeaderError, tls.AlertError,
		x509.UnknownAuthorityError, x509.HostnameError, x509.CertificateInvalidError, x509.SystemRootsError:
		visit(errorLeaf{kind: leafTLS})

		return
	}

	if errCause := errors.Unwrap(err); errCause != nil {
		op, ok := err.(*net.OpError)
		walkError(errCause, isConnect || ok && op.Op == "dial", func(leaf errorLeaf) {
			if n, ok := err.(net.Error); ok &&
				(leaf.kind == leafOther || leaf.kind == leafNetwork || leaf.kind == leafClosed) {
				if n.Timeout() {
					leaf.kind = leafDeadline
				} else if leaf.kind == leafOther {
					leaf.kind = leafNetwork
				}
			}

			visit(leaf)
		})

		return
	}

	if errors.Is(err, context.Canceled) {
		visit(errorLeaf{kind: leafCanceled})

		return
	}

	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, puddle.ErrClosedPool) {
		visit(errorLeaf{kind: leafClosed, isConnect: isConnect})

		return
	}

	if errors.Is(err, ErrBreakerOpen) {
		visit(errorLeaf{kind: leafBreakerOpen})

		return
	}

	if n, isNetwork := err.(net.Error); isNetwork {
		if n.Timeout() {
			visit(errorLeaf{kind: leafDeadline, isConnect: isConnect})

			return
		}

		visit(errorLeaf{kind: leafNetwork, isConnect: isConnect})

		return
	}

	visit(errorLeaf{kind: leafOther, isConnect: isConnect})
}

func isLeafUnavailable(leaf errorLeaf) bool {
	switch leaf.kind {
	case leafServer:
		return isUnavailableState(leaf.code)
	case leafDeadline, leafOther:
		return leaf.isConnect
	case leafTLS, leafClosed, leafNetwork, leafRole, leafBreakerOpen:
		return true
	default:
		return false
	}
}

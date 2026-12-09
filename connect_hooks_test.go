package pgfx

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestConnectHookErrorContract(t *testing.T) {
	errOriginal := errors.New("hook failed")
	wrapped := wrapConnectHookError(errOriginal)
	if !errors.Is(wrapped, errOriginal) || wrapped.Error() != errOriginal.Error() {
		t.Fatal("hook error contract changed")
	}
	if wrapConnectHookError(nil) != nil {
		t.Fatal("nil error was wrapped")
	}
	preferred := &pgconn.NotPreferredError{}
	if wrapConnectHookError(preferred) != preferred {
		t.Fatal("prefer-standby signal was wrapped")
	}
}

//go:build integration

package pgfx

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestTLSHostFallbackIntegration(t *testing.T) {
	ctl := os.Getenv("PGFX_HEALTH_PG_CTL")
	if len(ctl) == 0 {
		t.Skip("requires PGFX_HEALTH_PG_CTL and OpenSSL")
	}

	clearTLSSettings(t)

	dir := t.TempDir()
	password := rand.Text()
	ca := filepath.Join(dir, "ca.crt")
	other := filepath.Join(dir, "other.crt")

	for _, cert := range []string{ca, other} {
		runTLSCommand(
			t,
			dir,
			"openssl",
			"req",
			"-x509",
			"-newkey",
			"rsa:2048",
			"-nodes",
			"-days",
			"1",
			"-subj",
			"/CN="+filepath.Base(cert),
			"-keyout",
			cert+".key",
			"-out",
			cert,
			"-addext",
			"basicConstraints=critical,CA:TRUE",
		)
	}

	primary, stop := startTLSNode(t, ctl, dir, "primary", password)
	fallback, _ := startTLSNode(t, ctl, dir, "fallback", password)

	t.Setenv("PGHOST", "127.0.0.1,localhost")
	t.Setenv("PGPORT", primary+","+fallback)
	t.Setenv("PGPASSWORD", password)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	open := func(mode, name, root string) *pgxpool.Pool {
		t.Helper()

		cfg := Config{
			User:     "postgres",
			Database: "postgres",
			TLS:      TLSConfig{Mode: mode, ServerName: name, RootCert: root},
		}

		config, err := cfg.poolConfig(makeOptions())
		require.NoError(t, err)
		config.MaxConns = 1

		pool, err := pgxpool.NewWithConfig(ctx, config)
		require.NoError(t, err)
		t.Cleanup(pool.Close)

		return pool
	}

	pool := open("verify-full", "db.internal", ca)
	checkTLSNode(t, ctx, pool, "primary")
	stop()
	checkTLSNode(t, ctx, pool, "fallback")

	for _, name := range []string{"wrong.internal", ""} {
		var mismatch x509.HostnameError

		require.ErrorAs(t, open("verify-full", name, ca).Ping(ctx), &mismatch)
		require.Equal(t, "fallback", mismatch.Certificate.Subject.CommonName)
	}

	var unknown x509.UnknownAuthorityError

	require.ErrorAs(t, open("verify-full", "db.internal", other).Ping(ctx), &unknown)

	for _, mode := range []string{"allow", "prefer"} {
		checkTLSNode(t, ctx, open(mode, "db.internal", ca), "fallback")
	}
}

func checkTLSNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()

	const query = `
SELECT current_setting('cluster_name'), ssl, version, cipher
FROM pg_stat_ssl
WHERE pid = pg_backend_pid()
`

	var (
		got, version, cipher string
		isSecure             bool
	)

	err := pool.QueryRow(ctx, query).Scan(&got, &isSecure, &version, &cipher)

	if node == "fallback" {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.AdminShutdown {
			err = pool.QueryRow(ctx, query).Scan(&got, &isSecure, &version, &cipher)
		}
	}

	require.NoError(t, err)
	require.Equal(t, node, got)
	require.True(t, isSecure)
	require.NotEmpty(t, version)
	require.NotEmpty(t, cipher)
	t.Log(node, version, cipher)
}

func startTLSNode(t *testing.T, ctl, dir, name, password string) (string, func()) {
	t.Helper()

	data := filepath.Join(dir, name)
	pw := filepath.Join(dir, name+".pw")

	require.NoError(t, os.WriteFile(pw, []byte(password+"\n"), 0600))
	runTLSCommand(
		t,
		dir,
		filepath.Join(filepath.Dir(ctl), "initdb"),
		"-D",
		data,
		"-U",
		"postgres",
		"--no-locale",
		"-E",
		"UTF8",
		"--auth-host=scram-sha-256",
		"--auth-local=trust",
		"--pwfile="+pw,
	)

	runTLSCommand(
		t,
		data,
		"openssl",
		"req",
		"-new",
		"-newkey",
		"rsa:2048",
		"-nodes",
		"-subj",
		"/CN="+name,
		"-keyout",
		"server.key",
		"-out",
		"server.csr",
	)
	require.NoError(t, os.Chmod(filepath.Join(data, "server.key"), 0600))

	const ext = "subjectAltName=DNS:db.internal\nextendedKeyUsage=serverAuth\n"

	require.NoError(t, os.WriteFile(filepath.Join(data, "server.ext"), []byte(ext), 0600))
	runTLSCommand(
		t,
		data,
		"openssl",
		"x509",
		"-req",
		"-in",
		"server.csr",
		"-days",
		"1",
		"-CA",
		"../ca.crt",
		"-CAkey",
		"../ca.crt.key",
		"-CAcreateserial",
		"-extfile",
		"server.ext",
		"-out",
		"server.crt",
	)

	const hba = "hostssl all all 127.0.0.1/32 scram-sha-256\n"

	require.NoError(t, os.WriteFile(filepath.Join(data, "pg_hba.conf"), []byte(hba), 0600))

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, listener.Close())
	require.NoError(t, err)

	config := strings.Join([]string{
		"ssl = on",
		"listen_addresses = '127.0.0.1'",
		"unix_socket_directories = ''",
		"cluster_name = '" + name + "'",
		"port = " + port,
	}, "\n")

	require.NoError(t, os.WriteFile(filepath.Join(data, "postgresql.conf"), []byte(config+"\n"), 0600))

	stop := func() {
		t.Helper()
		if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); os.IsNotExist(err) {
			return
		}

		runTLSCommand(t, data, ctl, "-D", data, "-m", "fast", "-w", "stop")
	}

	t.Cleanup(stop)

	logPath := filepath.Join(data, "server.log")
	defer func() {
		if t.Failed() {
			logTLSStartupFailure(t, logPath, password)
		}
	}()

	runTLSCommand(t, data, ctl, "-D", data, "-l", logPath, "-w", "start")

	return port, stop
}

func logTLSStartupFailure(t *testing.T, path, password string) {
	t.Helper()

	const maxBytes = 4096

	file, err := os.Open(path)
	if err != nil {
		t.Logf("cannot open PostgreSQL startup log: %v", err)

		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		t.Logf("cannot stat PostgreSQL startup log: %v", err)

		return
	}

	buf := make([]byte, maxBytes+len(password))
	n, err := file.ReadAt(buf, max(0, info.Size()-int64(len(buf))))
	if err != nil && !errors.Is(err, io.EOF) {
		t.Logf("cannot read PostgreSQL startup log: %v", err)

		return
	}

	log := strings.ReplaceAll(string(buf[:n]), password, "[redacted]")
	t.Logf("PostgreSQL startup log:\n%s", log[max(0, len(log)-maxBytes):])
}

func runTLSCommand(t *testing.T, dir, command string, args ...string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir

	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s: %s", command, output)
}

func TestPoolTLSRefusal(t *testing.T) {
	cfg := makeIntegrationConfig(t, time.Second)
	backup := makeTestPool(t, cfg)
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	db := makeTestPool(
		t,
		cfg,
		WithTLS(&tls.Config{ServerName: "localhost"}),
		WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.BeforeConnect = func(_ context.Context, cfg *pgx.ConnConfig) error {
				cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
					client, server := net.Pipe()

					go func() {
						defer server.Close()

						var request [8]byte

						if _, err := io.ReadFull(server, request[:]); err == nil {
							_, _ = server.Write([]byte{'N'})
						}
					}()

					return client, nil
				}

				return nil
			}
		}),
	)
	checkConnectFallback(t, db, backup, true, true)
}

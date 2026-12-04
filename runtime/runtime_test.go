package runtime_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nyaruka/courier/v26/runtime"
	"github.com/nyaruka/courier/v26/testsuite"
	"github.com/nyaruka/gocommon/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDBDiscardsReadOnlyConns(t *testing.T) {
	rt := testsuite.NewRuntime(t)
	ctx := t.Context()

	rt.DB.SetMaxOpenConns(1)

	backendPID := func() int {
		var pid int
		require.NoError(t, rt.DB.GetContext(ctx, &pid, `SELECT pg_backend_pid()`))
		return pid
	}

	pid1 := backendPID()

	// make the connection behave like one left on a former primary after a failover
	rt.DB.MustExecContext(ctx, `SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY`)

	_, err := rt.DB.ExecContext(ctx, `DELETE FROM msgs_msg WHERE id = 0`)
	assert.ErrorContains(t, err, "read-only transaction")

	// the pool should have discarded that connection and opened a new one
	assert.NotEqual(t, pid1, backendPID())
}

func TestHTTPProxied(t *testing.T) {
	// the default config uses virtual-host style S3 URLs, which require a resolvable region
	t.Setenv("AWS_REGION", "us-east-1")

	// without SendProxyURL configured, HTTP.Proxied is the same client as HTTP.Default
	cfg := runtime.NewDefaultConfig()
	require.NoError(t, cfg.Parse())

	rt, err := newRuntimeForHTTPTest(cfg)
	require.NoError(t, err)
	assert.Same(t, rt.HTTP.Default, rt.HTTP.Proxied)

	// the blocklist Config.Parse built is baked into the client's transport, so a request to a disallowed address
	// is rejected without dialing. This is the assertion that fails if a runtime is ever built from a config that
	// wasn't parsed, since an unparsed config yields an empty blocklist rather than an error.
	_, err = rt.HTTP.Default.Get("http://127.0.0.1:1/")
	assert.ErrorIs(t, err, httpx.ErrAccessConfig)

	// stand up a stub forward proxy; a forward-proxied http:// request arrives here carrying the
	// target's host, which lets us confirm the proxied client actually routes through it. The access
	// control wrapped onto the transport hides the underlying *http.Transport, so we assert on
	// behavior rather than inspecting the proxy func directly.
	var proxiedHost string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	// with SendProxyURL configured, HTTP.Proxied is a distinct client that routes through the proxy.
	// clear the SSRF blocklist so the IP-literal target below (never actually dialed) isn't rejected
	// by access control before it can be proxied.
	cfg = runtime.NewDefaultConfig()
	cfg.DisallowedNetworks = nil
	cfg.SendProxyURL = proxy.URL
	require.NoError(t, cfg.Parse())

	rt, err = newRuntimeForHTTPTest(cfg)
	require.NoError(t, err)
	require.NotSame(t, rt.HTTP.Default, rt.HTTP.Proxied)

	resp, err := rt.HTTP.Proxied.Get("http://93.184.216.34/hook")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, "93.184.216.34", proxiedHost, "proxied client should route through the configured proxy")
}

func TestHTTPInternal(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")

	cfg := runtime.NewDefaultConfig()
	require.NoError(t, cfg.Parse())

	rt, err := newRuntimeForHTTPTest(cfg)
	require.NoError(t, err)

	// a server on a private address (loopback), which the default blocklist disallows, and which redirects /redirect
	// to /target
	var targetHit bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, err = rt.HTTP.Default.Get(server.URL + "/target")
	assert.ErrorIs(t, err, httpx.ErrAccessConfig)

	_, err = rt.HTTP.Proxied.Get(server.URL + "/target")
	assert.ErrorIs(t, err, httpx.ErrAccessConfig)

	resp, err := rt.HTTP.Internal.Get(server.URL + "/target")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, targetHit)

	// redirects aren't followed
	targetHit = false
	resp, err = rt.HTTP.Internal.Get(server.URL + "/redirect")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.False(t, targetHit)
}

// newRuntimeForHTTPTest constructs a Runtime by calling NewRuntime, which builds the HTTP clients we want
// to assert on. NewRuntime also tries to open a DB pool etc., but those don't dial
// until used, so this is safe for unit tests focused on the HTTP plumbing.
func newRuntimeForHTTPTest(cfg *runtime.Config) (*runtime.Runtime, error) {
	return runtime.NewRuntime(cfg)
}

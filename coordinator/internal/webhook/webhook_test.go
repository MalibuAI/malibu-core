package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "255.255.255.255": false,
		"::1": false, "fd00::1": false, "fe80::1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false,
		"64:ff9b::a00:1": false, "2002:a00:1::": false, "2001:0:a00:1::": false, "198.18.0.1": false, "224.0.0.1": false,
		"::7f00:1": false, "::ffff:0:7f00:1": false, "3fff::1": false, "5f00::1": false, "2001:100::1": false,
	} {
		if got := PublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("PublicAddr(%s)=%v want %v", addr, got, want)
		}
	}
}

func TestValidateURL(t *testing.T) {
	for _, ok := range []string{"https://hooks.example.com/malibu", "https://example.com:443/x?y=1", "https://8.8.8.8/hook"} {
		if err := ValidateURL(ok); err != nil {
			t.Errorf("ValidateURL(%q)=%v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "http://example.com/x", "https://example.com:8443/x", "https://user:pw@example.com/x",
		"https://example.com/x#frag", "https://localhost/x", "https://metadata/x", "https://127.0.0.1/x",
		"https://[::1]/x", "https://169.254.169.254/latest", "https://10.0.0.1/x", "https://foo.internal/x",
		"https://printer.local/x", "ftp://example.com/x", " https://example.com/x", "https:///x",
		"https://" + strings.Repeat("a", MaxURLLength) + ".com/",
	} {
		if err := ValidateURL(bad); err == nil {
			t.Errorf("ValidateURL(%q) accepted", bad)
		}
	}
}

func TestClientSignsAndRefusesPrivateAddresses(t *testing.T) {
	var gotSig, gotEvent string
	var gotBody []byte
	var srvHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvHits.Add(1)
		gotSig, gotEvent = r.Header.Get(SignatureHeader), r.Header.Get(EventHeader)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	// httptest listens on 127.0.0.1; reach it through a public-looking name.
	url := strings.Replace(srv.URL, "127.0.0.1", "example.com", 1)
	url = strings.Replace(url, ":"+strings.Split(srv.URL, ":")[2], "", 1)
	now := time.Unix(1700000000, 0)
	body := []byte(`{"type":"balance.test"}`)

	// The default client refuses the loopback address at dial time, even
	// though the URL itself is valid.
	tr := srv.Client().Transport.(*http.Transport).Clone()
	blocked := NewClient(Options{TLSConfig: tr.TLSClientConfig})
	blocked.http.Transport.(*http.Transport).DialContext = wrapDial(blocked.http.Transport.(*http.Transport).DialContext, srv.Listener.Addr().String())
	if res := blocked.Post(context.Background(), url+"/hook", "whsec_x", "balance.test", "d1", body, now); res.Delivered || res.Err != "connection_error" || srvHits.Load() != 0 {
		t.Fatalf("loopback delivery: %+v", res)
	}

	allowed := NewClient(Options{TLSConfig: tr.TLSClientConfig, AllowAddr: func(netip.Addr) bool { return true }})
	allowed.http.Transport.(*http.Transport).DialContext = wrapDial(allowed.http.Transport.(*http.Transport).DialContext, srv.Listener.Addr().String())
	res := allowed.Post(context.Background(), url+"/hook", "whsec_x", "balance.test", "d1", body, now)
	if !res.Delivered || res.Status != http.StatusNoContent || gotEvent != "balance.test" || string(gotBody) != string(body) {
		t.Fatalf("delivery %+v event %q body %s", res, gotEvent, gotBody)
	}
	mac := hmac.New(sha256.New, []byte("whsec_x"))
	mac.Write([]byte("1700000000." + string(body)))
	if gotSig != "t=1700000000,v1="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature %q", gotSig)
	}

	// Redirects are not followed.
	redir := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://169.254.169.254/", http.StatusFound)
	}))
	defer redir.Close()
	fresh := NewClient(Options{TLSConfig: redir.Client().Transport.(*http.Transport).TLSClientConfig, AllowAddr: func(netip.Addr) bool { return true }})
	fresh.http.Transport.(*http.Transport).DialContext = wrapDial(fresh.http.Transport.(*http.Transport).DialContext, redir.Listener.Addr().String())
	if res := fresh.Post(context.Background(), url+"/hook", "whsec_x", "balance.test", "d2", body, now); res.Delivered || res.Status != http.StatusFound {
		t.Fatalf("redirect followed or misreported: %+v", res)
	}
}

// wrapDial sends every connection to target while keeping the dialer's
// address check, which runs on the address actually dialed.
func wrapDial(dial func(context.Context, string, string) (net.Conn, error), target string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, target)
	}
}

package imagex

// D4 private-host guard + E1 decode cap.
import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestValidateImageURLPrivate(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "")
	for _, raw := range []string{
		"http://127.0.0.1:8420/x.jpg",
		"http://10.0.0.5/x.jpg",
		"http://172.17.0.1/x.jpg",
		"http://192.168.1.1/x.jpg",
		"http://169.254.169.254/latest/meta-data",
		"http://[::1]/x.jpg",
		"http://[fe80::1]/x.jpg",
		"http://100.64.0.1/x.jpg",
		"http://localhost/x.jpg",
		"http://nas.local/x.jpg",
		"ftp://example.com/x.jpg",
		"http://user:pass@example.com/x.jpg",
	} {
		if err := validateImageURL(raw); err == nil {
			t.Errorf("validateImageURL(%q) = nil, want refusal", raw)
		}
	}
	for _, raw := range []string{
		"https://image.tmdb.org/t/p/w500/abc.jpg",
		"http://8.8.8.8/x.jpg",
	} {
		if err := validateImageURL(raw); err != nil {
			t.Errorf("validateImageURL(%q) = %v, want ok", raw, err)
		}
	}
	// Escape hatch for a deliberate LAN mirror.
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "1")
	if err := validateImageURL("http://192.168.1.1/x.jpg"); err != nil {
		t.Errorf("allow-private escape hatch: %v", err)
	}
}

func TestGuardedDialRefusesPrivateLiteral(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "")
	if _, err := guardedDialContext(context.Background(),
		"tcp", "127.0.0.1:8420"); err == nil {
		t.Fatal("dial to loopback must be refused before connecting")
	}
	if isPublicIP(net.ParseIP("203.0.113.9")) {
		t.Fatal("TEST-NET-3 must not count as public")
	}
	if !isPublicIP(net.ParseIP("93.184.216.34")) {
		t.Fatal("public IP rejected")
	}
}

func TestServeRemotePrivateRefusedNoFetch(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "")
	t.Setenv("TESEA_IMAGE_CACHE_DIR", t.TempDir())
	imageCacheDirCache.Lock()
	imageCacheDirCache.env, imageCacheDirCache.dir = "", ""
	imageCacheDirCache.Unlock()
	r := httptest.NewRequest("GET", "/rest/getCoverArt?id=x", nil)
	w := httptest.NewRecorder()
	if ServeRemote(w, r, "http://127.0.0.1:8420/cover.jpg", nil) {
		t.Fatal("private cover URL must be refused")
	}
	// Redirect hop to a private host is re-validated (layer 1).
	client, err := imageHTTPClient("https://example.com/a.jpg", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://192.168.1.1/a.jpg", nil)
	if err := client.CheckRedirect(req, []*http.Request{req}); err == nil {
		t.Fatal("redirect to private host must be refused")
	}
}

func TestDecodeSemCapTwo(t *testing.T) {
	r1, ok1 := acquireDecode()
	r2, ok2 := acquireDecode()
	if !ok1 || !ok2 {
		t.Fatal("first two decode slots must succeed")
	}
	// Third waiter times out (shorten via direct channel check:
	// acquireDecode waits decodeWaitTimeout, so probe the sem).
	select {
	case decodeSem <- struct{}{}:
		t.Fatal("decode sem must cap at 2")
	default:
	}
	r1()
	r3, ok3 := acquireDecode()
	if !ok3 {
		t.Fatal("slot must free after release")
	}
	r2()
	r3()
	if cap(decodeSem) != 2 {
		t.Fatalf("decodeSem cap=%d want 2", cap(decodeSem))
	}
}

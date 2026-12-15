package archive

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeQB is a minimal qBittorrent WebUI double. loginStatus/loginBody
// model 4.x (200 "Ok.") vs 5.x (204 empty); stop404 models a 4.x
// server that only knows pause/resume.
type fakeQB struct {
	loginStatus int
	loginBody   string
	stop404     bool
	paths       []string
	lastQuery   string
}

func (f *fakeQB) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v2/auth/login":
			r.ParseForm()
			if r.Form.Get("username") != "u" || r.Form.Get("password") != "p" {
				fmt.Fprint(w, "Fails.")
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
			w.WriteHeader(f.loginStatus)
			fmt.Fprint(w, f.loginBody)
		case "/api/v2/torrents/info":
			f.lastQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
				{"hash":"aaa","name":"done","progress":1,"state":"uploading","category":"tesee","content_path":"/dl/done.mkv","size":100},
				{"hash":"bbb","name":"half","progress":0.5,"state":"downloading","category":"tesee","content_path":"/dl/half","size":200},
				{"hash":"ccc","name":"paused-done","progress":1,"state":"stoppedUP","category":"other","size":300}
			]`)
		case "/api/v2/torrents/stop", "/api/v2/torrents/start":
			if f.stop404 {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/pause", "/api/v2/torrents/resume", "/api/v2/torrents/delete":
			w.WriteHeader(http.StatusOK)
		case "/api/v2/app/version":
			fmt.Fprint(w, "v5.0.0")
		default:
			http.NotFound(w, r)
		}
	})
}

func TestQBLoginListCompleted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"4x", http.StatusOK, "Ok."},
		{"5x", http.StatusNoContent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeQB{loginStatus: tc.status, loginBody: tc.body}
			srv := httptest.NewServer(fake.handler())
			defer srv.Close()
			qb := &QBClient{BaseURL: srv.URL, Username: "u", Password: "p"}
			rows, err := qb.ListTesee(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if fake.lastQuery != "category=tesee" {
				t.Errorf("query=%q", fake.lastQuery)
			}
			if len(rows) != 3 {
				t.Fatalf("rows=%d", len(rows))
			}
			if !rows[0].Completed() || rows[0].Group() != "completed" || !rows[0].IsTesee() {
				t.Errorf("done row=%+v", rows[0])
			}
			if rows[1].Completed() || rows[1].Group() != "downloading" {
				t.Errorf("half row=%+v", rows[1])
			}
			if !rows[2].Completed() {
				t.Errorf("stoppedUP must be completed: %+v", rows[2])
			}
		})
	}
	// Bad credentials: error, and it must not leak the password.
	fake := &fakeQB{loginStatus: http.StatusOK, loginBody: "Ok."}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	qb := &QBClient{BaseURL: srv.URL, Username: "u", Password: "wrong-secret"}
	err := qb.Login(context.Background())
	if err == nil || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("login err=%v", err)
	}
}

func TestQBPauseResumeStopStartCompat(t *testing.T) {
	ctx := context.Background()
	// 5.x: stop/start succeed directly, no pause/resume calls.
	fake := &fakeQB{loginStatus: http.StatusNoContent}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	qb := &QBClient{BaseURL: srv.URL, Username: "u", Password: "p"}
	if err := qb.Pause(ctx, "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := qb.Resume(ctx, "aaa"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(fake.paths, " ")
	if !strings.Contains(joined, "/api/v2/torrents/stop") ||
		!strings.Contains(joined, "/api/v2/torrents/start") ||
		strings.Contains(joined, "pause") || strings.Contains(joined, "resume") {
		t.Errorf("5x paths=%v", fake.paths)
	}
	// 4.x: stop/start 404 → fall back to pause/resume.
	fake4 := &fakeQB{loginStatus: http.StatusOK, loginBody: "Ok.", stop404: true}
	srv4 := httptest.NewServer(fake4.handler())
	defer srv4.Close()
	qb4 := &QBClient{BaseURL: srv4.URL, Username: "u", Password: "p"}
	if err := qb4.Pause(ctx, "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := qb4.Resume(ctx, "aaa"); err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(fake4.paths, " ")
	if !strings.Contains(joined, "/api/v2/torrents/pause") ||
		!strings.Contains(joined, "/api/v2/torrents/resume") {
		t.Errorf("4x paths=%v", fake4.paths)
	}
}

// TestQBAddTorrentURLAndFile covers the manual download-add path:
// multipart urls/category fields, file upload, 409 already-exists,
// and the 200 "Fails." refusal that must not read as success.
func TestQBAddTorrentURLAndFile(t *testing.T) {
	ctx := context.Background()
	var category, urls, fileName, fileBody string
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(1 << 20)
			category = r.FormValue("category")
			urls = r.FormValue("urls")
			if f, h, err := r.FormFile("torrents"); err == nil {
				buf := make([]byte, 64)
				n, _ := f.Read(buf)
				fileName, fileBody = h.Filename, string(buf[:n])
				f.Close()
			}
			switch mode {
			case "conflict":
				w.WriteHeader(http.StatusConflict)
			case "fails":
				fmt.Fprint(w, "Fails.")
			default:
				fmt.Fprint(w, "Ok.")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	qb := &QBClient{BaseURL: srv.URL, Username: "u", Password: "p"}

	if err := qb.AddTorrentURL(ctx, "magnet:?xt=urn:btih:abc", TeseeCategory); err != nil {
		t.Fatal(err)
	}
	if category != "tesee" || !strings.Contains(urls, "magnet:") {
		t.Errorf("add form category=%q urls=%q", category, urls)
	}
	if err := qb.AddTorrentFile(ctx, "a.torrent", []byte("d4:infoe"), TeseeCategory); err != nil {
		t.Fatal(err)
	}
	if fileName != "a.torrent" || fileBody != "d4:infoe" {
		t.Errorf("add file name=%q body=%q", fileName, fileBody)
	}
	mode = "conflict"
	if err := qb.AddTorrentURL(ctx, "magnet:?xt=urn:btih:abc", TeseeCategory); err != ErrTorrentExists {
		t.Errorf("409 err=%v, want ErrTorrentExists", err)
	}
	mode = "fails"
	if err := qb.AddTorrentURL(ctx, "magnet:?xt=urn:btih:bad", TeseeCategory); err == nil ||
		!strings.Contains(err.Error(), "拒绝添加") {
		t.Errorf("Fails. err=%v, want refusal", err)
	}
	// Unconfigured client refuses without network.
	if err := (&QBClient{}).AddTorrentURL(ctx, "magnet:?xt=urn:btih:abc", TeseeCategory); err == nil ||
		!strings.Contains(err.Error(), "未配置") {
		t.Errorf("unconfigured err=%v", err)
	}
}

//go:build !drives_readonly

package drives

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestOSSSigningVector(t *testing.T) {
	sts := ossStringToSign("PUT", "application/octet-stream", "Mon, 01 Jan 2024 00:00:00 GMT",
		map[string]string{"x-oss-security-token": "faketoken", "x-oss-callback": "Y2I="},
		"bucket1", "obj/name.mkv", [][2]string{{"partNumber", "2"}, {"uploadId", "up123"}})
	want := "PUT\n\napplication/octet-stream\nMon, 01 Jan 2024 00:00:00 GMT\n" +
		"x-oss-callback:Y2I=\nx-oss-security-token:faketoken\n" +
		"/bucket1/obj/name.mkv?partNumber=2&uploadId=up123"
	if sts != want {
		t.Fatalf("string-to-sign = %q", sts)
	}
	if got := ossAuthorization("fakesecret", "fakeid", sts); got != "OSS fakeid:0HTMeFAt3meFJha74c8N9+S/E2k=" {
		t.Fatalf("oss auth = %s", got)
	}
	// Bare subresource key (no '=') for uploads initiation.
	if got := ossSubresourceQuery([][2]string{{"uploads", ""}}); got != "uploads" {
		t.Fatalf("subresource = %q", got)
	}
	if partSizeFor(0) != 10485760 || partSizeFor(10*1024*1024) != 10485760 ||
		partSizeFor(200*1024*1024*1024) != 21504000 {
		t.Fatal("part size mismatch")
	}
}

func TestHashFileAndRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.bin")
	data := bytes.Repeat([]byte("hello"), 40000) // 200000 bytes > 128KiB
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := HashFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.Size != 200000 || len(h.SHA1) != 40 || h.SHA1 == h.PreID {
		t.Fatalf("hash = %+v", h)
	}
	small := filepath.Join(dir, "s.bin")
	if err := os.WriteFile(small, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	h2, err := HashFile(small, nil)
	if err != nil {
		t.Fatal(err)
	}
	// sha1("hello") uppercase; preid == full for small files.
	if h2.SHA1 != "AAF4C61DDCC5E8A2DABEDE0F3B482CD9AEA9434D" || h2.PreID != h2.SHA1 {
		t.Fatalf("small hash = %+v", h2)
	}
	r, err := SHA1Range(small, 0, 4)
	if err != nil || r != h2.SHA1 {
		t.Fatalf("range = %s err=%v", r, err)
	}
	r, err = SHA1Range(small, 3, 999) // end clamped
	if err != nil || r == "" {
		t.Fatalf("clamped range err=%v", err)
	}
	if _, err := SHA1Range(small, 5, 9); err == nil {
		t.Fatal("expected error for start beyond EOF")
	}
}

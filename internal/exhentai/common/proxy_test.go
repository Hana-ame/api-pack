package common

import (
	"bytes"
	"testing"
)

func TestIsHTMLContentType(t *testing.T) {
	cases := []struct {
		ct   string
		want bool
	}{
		{"text/html; charset=UTF-8", true},
		{"TEXT/HTML", true},
		{"image/jpeg", false},
		{"application/octet-stream", false},
		{"application/json", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsHTMLContentType(tc.ct); got != tc.want {
			t.Errorf("IsHTMLContentType(%q) = %v, want %v", tc.ct, got, tc.want)
		}
	}
}

func TestTransformContent(t *testing.T) {
	in := []byte(`<html><head><title>Ex</title></head><body>` +
		`<a href="https://exhentai.org/g/1/abc/">g</a>` +
		`<img src="https://s.exhentai.org/t/1.jpg">` +
		`<script>var api="https://s.exhentai.org/api.php"; var api2="https://ehgt.org/api.php"; u.value=999;</script>` +
		`<script defer src="https://static.cloudflareinsights.com/beacon.min.js/v1"></script>` +
		`</body></html>`)

	got := TransformContent(in)

	if !bytes.Contains(got, []byte(`<head><script> window.onbeforeinstallprompt`)) {
		t.Fatalf("head injection missing: %s", got)
	}
	if bytes.Contains(got, []byte("https://exhentai.org")) {
		t.Fatalf("exhentai origin not stripped: %s", got)
	}
	if !bytes.Contains(got, []byte(`src="https://ehgt.org/t/1.jpg"`)) {
		t.Fatalf("s.exhentai.org not rewritten to ehgt.org: %s", got)
	}
	if !bytes.Contains(got, []byte(`var api="/api.php"; var api2="https://ehgt.org/api.php";`)) {
		t.Fatalf("api.php first-only replacement mismatch: %s", got)
	}
	if !bytes.Contains(got, []byte("u.value=114514")) {
		t.Fatalf("u.value not rewritten: %s", got)
	}
	if bytes.Contains(got, []byte("cloudflareinsights.com")) {
		t.Fatalf("cloudflare beacon not stripped: %s", got)
	}
}

func TestStripCloudflareBeacon(t *testing.T) {
	in := []byte(`<html><body><script defer src="https://static.cloudflareinsights.com/beacon.min.js/vcd" data-cf-beacon='{"token":"1"}'></script><p>ok</p></body></html>`)
	got := StripCloudflareBeacon(in)
	want := []byte(`<html><body><p>ok</p></body></html>`)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

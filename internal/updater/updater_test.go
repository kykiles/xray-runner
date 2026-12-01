package updater

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCoreAssetName(t *testing.T) {
	tests := []struct {
		goos, goarch, want string
	}{
		{"linux", "amd64", "Xray-linux-64.zip"},
		{"linux", "386", "Xray-linux-32.zip"},
		{"linux", "arm64", "Xray-linux-arm64-v8a.zip"},
		{"darwin", "amd64", "Xray-macos-64.zip"},
		{"darwin", "arm64", "Xray-macos-arm64-v8a.zip"},
		{"windows", "amd64", "Xray-windows-64.zip"},
		{"plan9", "amd64", ""},
		{"linux", "riscv64", ""},
	}
	for _, tt := range tests {
		if got := coreAssetName(tt.goos, tt.goarch); got != tt.want {
			t.Errorf("coreAssetName(%q,%q) = %q, want %q", tt.goos, tt.goarch, got, tt.want)
		}
	}
}

func TestCoreAssetPicksCurrentPlatform(t *testing.T) {
	want := coreAssetName(runtime.GOOS, runtime.GOARCH)
	if want == "" {
		t.Skip("platform not mapped")
	}
	r := Release{Assets: []Asset{
		{Name: "Xray-otheros-64.zip", URL: "x"},
		{Name: want, URL: "right"},
		{Name: geoipName, URL: "g"},
	}}
	a, ok := CoreAsset(r)
	if !ok || a.URL != "right" {
		t.Fatalf("CoreAsset = %+v, ok=%v; want the %q asset", a, ok, want)
	}
}

// TestGeoAssets: the full geoip is picked over lite, and both come back under
// the names they are installed as — the names installGeo insists on.
func TestGeoAssets(t *testing.T) {
	r := Release{Assets: []Asset{
		{Name: "geoip-lite.dat", URL: "lite"},
		{Name: "geoip-full.dat", URL: "ip"},
		{Name: "geoip-full.dat.sha256sum", URL: "ip-sum"},
		{Name: "geosite-expand.dat", URL: "expand"},
		{Name: "geosite.dat", URL: "site"},
		{Name: "geosite.dat.gz", URL: "site-gz"},
	}}
	ip, site, ok := GeoAssets(r)
	if !ok || ip.URL != "ip" || site.URL != "site" {
		t.Fatalf("GeoAssets = %q,%q,%v; want the full geoip and the plain geosite", ip.URL, site.URL, ok)
	}
	if ip.Name != geoipName || site.Name != geositeName {
		t.Errorf("GeoAssets names = %q,%q; want %q,%q", ip.Name, site.Name, geoipName, geositeName)
	}

	// A release with Loyalsoldier's layout (plain geoip.dat) is not ours: no full
	// geoip, nothing installed.
	if _, _, ok := GeoAssets(Release{Assets: []Asset{{Name: "geoip.dat", URL: "ip"}, {Name: "geosite.dat", URL: "site"}}}); ok {
		t.Error("GeoAssets ok without geoip-full.dat")
	}
	if _, _, ok := GeoAssets(Release{Assets: []Asset{{Name: "geoip-full.dat", URL: "ip"}}}); ok {
		t.Error("GeoAssets ok with geosite missing")
	}
}

func TestExtractZipFile(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "core.zip")
	writeZip(t, zipPath, map[string]string{
		"README.md": "docs",
		"xray":      "BINARY",
	})

	zf, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zf.Close()

	var got bytes.Buffer
	if err := extractZipFile(zf, "xray", &got); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if got.String() != "BINARY" {
		t.Errorf("extracted %q, want BINARY", got.String())
	}

	if err := extractZipFile(zf, "missing", io.Discard); err == nil {
		t.Error("extract of a missing entry should error")
	}
}

func TestSwapReplacesWithoutBackup(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "xray")
	if err := os.WriteFile(dst, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	newPath := dst + ".new"
	if err := os.WriteFile(newPath, []byte("NEW"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := swap(newPath, dst); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "NEW" {
		t.Errorf("dst = %q, want NEW", got)
	}
	if _, err := os.Stat(dst + ".bak"); !os.IsNotExist(err) {
		t.Errorf("swap left a .bak behind: stat err = %v", err)
	}
	if _, err := os.Stat(newPath); !os.IsNotExist(err) {
		t.Errorf("swap left the .new source behind: stat err = %v", err)
	}
}

func TestTrimToLatestStable(t *testing.T) {
	pre := func(tag string) Release { return Release{Tag: tag, Prerelease: true} }
	rel := func(tag string) Release { return Release{Tag: tag} }

	tests := []struct {
		name string
		in   []Release
		want []string // expected tags
	}{
		{"stable first", []Release{rel("v1.9"), rel("v1.8"), pre("v1.7-pre")}, []string{"v1.9"}},
		{"stable in middle", []Release{pre("v1.9-pre"), pre("v1.8-pre"), rel("v1.7"), pre("v1.6-pre")}, []string{"v1.9-pre", "v1.8-pre", "v1.7"}},
		{"no stable", []Release{pre("v1.9-pre"), pre("v1.8-pre")}, []string{"v1.9-pre", "v1.8-pre"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TrimToLatestStable(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("len = %d (%v), want %d (%v)", len(got), tags(got), len(tt.want), tt.want)
			}
			for i, r := range got {
				if r.Tag != tt.want[i] {
					t.Errorf("tag[%d] = %q, want %q", i, r.Tag, tt.want[i])
				}
			}
		})
	}
}

func tags(rels []Release) []string {
	out := make([]string, len(rels))
	for i, r := range rels {
		out[i] = r.Tag
	}
	return out
}

func TestParseDgst(t *testing.T) {
	const sum = "23cd9af937744d9723cd9af937744d9723cd9af937744d9723cd9af937744d97"
	body := "MD5= ee4e2ff7\nSHA1= b55b06e7\nSHA2-256= " + sum + "\nSHA2-512= e8bc40a0\n"
	got, err := parseDgst([]byte(body))
	if err != nil || got != sum {
		t.Fatalf("parseDgst = %q, %v; want the SHA2-256 hex", got, err)
	}
	if _, err := parseDgst([]byte("MD5= abc\nSHA1= def\n")); err == nil {
		t.Error("parseDgst without a SHA2-256 line should error")
	}
	// A SHA2-256 line holding no SHA-256 is malformed, not a hash to compare.
	if _, err := parseDgst([]byte("SHA2-256= 23cd9af937744d97\n")); err == nil {
		t.Error("parseDgst accepted a SHA2-256 value too short for a SHA-256")
	}
}

func TestParseSha256Sum(t *testing.T) {
	const sum = "07afbae04519eb7c07afbae04519eb7c07afbae04519eb7c07afbae04519eb7c"
	got, err := parseSha256Sum([]byte(sum + "  geoip.dat\n"))
	if err != nil || got != sum {
		t.Fatalf("parseSha256Sum = %q, %v", got, err)
	}
	if _, err := parseSha256Sum([]byte("   \n")); err == nil {
		t.Error("parseSha256Sum on empty content should error")
	}
	// A page served in place of the file is malformed, not a hash to compare.
	if _, err := parseSha256Sum([]byte("<!doctype html>\n<html>")); err == nil {
		t.Error("parseSha256Sum accepted content that is no SHA-256")
	}
}

func TestVerifySHA256(t *testing.T) {
	data := []byte("hello xray")
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])

	if err := verifySHA256(bytes.NewReader(data), "blob", want); err != nil {
		t.Errorf("verifySHA256 with the correct hash errored: %v", err)
	}
	if err := verifySHA256(bytes.NewReader(data), "blob", "deadbeef"); err == nil {
		t.Error("verifySHA256 with a wrong hash should error")
	}
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

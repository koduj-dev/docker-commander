package api

import (
	"archive/zip"
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// deepNamesBundle is a plain recovery bundle with a manifest and n entries
// whose names are 64 KiB of nested folders.
func deepNamesBundle(t *testing.T, n int) []byte {
	t.Helper()
	deep := strings.Repeat("a/", 32767)
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	mw, err := zw.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(mw, `{"version":%d}`, recoveryBundleVersion)
	for i := range n {
		if _, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("%d/%s", i, deep)[:65534], Method: zip.Store}); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return wrapPlainBundle(t, b.Bytes())
}

// Finding the manifest must not build archive/zip's fs.FS index (zr.Open):
// it synthesises an entry for every path prefix of every name, ~9 MiB and
// ~75 ms per 64 KiB-deep name. Read through zr.File it costs about the size
// of the names themselves.
func TestRecoveryManifestLookupIgnoresDeepNames(t *testing.T) {
	const n = 4
	bundle := deepNamesBundle(t, n)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	_, _, err := parseRecoveryBundle(bundle, "")
	runtime.ReadMemStats(&m1)
	alloc := m1.TotalAlloc - m0.TotalAlloc
	t.Logf("parse: err=%v, allocated %d KiB for a %d KiB bundle", err, alloc>>10, len(bundle)>>10)
	if alloc > 8<<20 {
		t.Fatalf("parsing a bundle of %d deep names allocated %d MiB: the fs.FS index is being built", n, alloc>>20)
	}
}

// zr.Open refused an ambiguous name; the loop must too, or the manifest
// checked could differ from the one another reader picks.
func TestRecoveryBundleWithTwoManifestsIsRefused(t *testing.T) {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for range 2 {
		w, err := zw.Create("manifest.json")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(w, `{"version":%d}`, recoveryBundleVersion)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseRecoveryBundle(wrapPlainBundle(t, b.Bytes()), ""); err == nil || !strings.Contains(err.Error(), "more than one manifest") {
		t.Fatalf("want two manifests refused, got %v", err)
	}
}

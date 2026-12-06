package docker

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func pocDirHeader(name string, uncompressed uint32, extra []byte) []byte {
	h := make([]byte, 46)
	binary.LittleEndian.PutUint32(h[0:], 0x02014b50)
	binary.LittleEndian.PutUint16(h[4:], 20)
	binary.LittleEndian.PutUint16(h[6:], 20)
	binary.LittleEndian.PutUint32(h[24:], uncompressed)
	binary.LittleEndian.PutUint16(h[28:], uint16(len(name)))
	binary.LittleEndian.PutUint16(h[30:], uint16(len(extra)))
	h = append(h, name...)
	return append(h, extra...)
}

func pocEOCD(records uint16, dirSize, dirOff uint32) []byte {
	e := make([]byte, 22)
	binary.LittleEndian.PutUint32(e[0:], 0x06054b50)
	binary.LittleEndian.PutUint16(e[8:], records)
	binary.LittleEndian.PutUint16(e[10:], records)
	binary.LittleEndian.PutUint32(e[12:], dirSize)
	binary.LittleEndian.PutUint32(e[16:], dirOff)
	return e
}

// archive/zip's base-offset fallback runs its full header parser on the
// directory offset taken as absolute. A decoy there that only that parser
// rejects (a maxed size with a zip64 extra too short for it) must not steer
// the check away from where zip.NewReader really reads 150,000 entries.
func TestZipCheckWalksBothStartsOfTheBaseOffsetFallback(t *testing.T) {
	var b bytes.Buffer
	// Decoy at 0: UncompressedSize=0xffffffff, zip64 extra with size 0.
	b.Write(pocDirHeader("", 0xffffffff, []byte{0x01, 0x00, 0x00, 0x00}))
	b.WriteString("XXXX") // ends the check's walk
	dirStart := b.Len()
	const n = 150_000
	one := pocDirHeader("a", 0, nil)
	for i := 0; i < n; i++ {
		b.Write(one)
	}
	dirSize := b.Len() - dirStart
	b.Write(pocEOCD(uint16(n%65536), uint32(dirSize), 0))
	data := b.Bytes()

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || uint64(len(zr.File)) <= MaxZipEntries {
		t.Fatalf("setup: zip.NewReader should read %d entries: err=%v", n, err)
	}
	if err := CheckZip(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrArchiveTooManyEntries) {
		t.Fatalf("the decoy steered the check past %d entries: %v", len(zr.File), err)
	}
}

// zip.NewReader preallocates the declared count when the file could hold
// that many headers, so a zip64 count of millions over one real entry costs
// ~size*8/30 bytes up front. The declared count is refused on its own.
func TestZipCheckRefusesAnOverstatedZip64Count(t *testing.T) {
	const size = int64(256 << 20) // a real 4 GiB upload scales this x16
	p := filepath.Join(t.TempDir(), "big.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var tail bytes.Buffer
	hdr := pocDirHeader("a", 0, nil)
	tail.Write(hdr)
	z64 := make([]byte, 56)
	binary.LittleEndian.PutUint32(z64[0:], 0x06064b50)
	binary.LittleEndian.PutUint64(z64[4:], 44)
	recs := uint64((size-int64(len(hdr)))/30) &^ 0xffff // keep mod 65536 == 1
	recs |= 1
	binary.LittleEndian.PutUint64(z64[24:], recs)
	binary.LittleEndian.PutUint64(z64[32:], recs)
	binary.LittleEndian.PutUint64(z64[40:], uint64(len(hdr)))
	tailLen := int64(len(hdr) + 56 + 20 + 22)
	dirOff := size - tailLen
	binary.LittleEndian.PutUint64(z64[48:], uint64(dirOff))
	tail.Write(z64)
	loc := make([]byte, 20)
	binary.LittleEndian.PutUint32(loc[0:], 0x07064b50)
	binary.LittleEndian.PutUint64(loc[8:], uint64(dirOff)+uint64(len(hdr)))
	binary.LittleEndian.PutUint32(loc[16:], 1)
	tail.Write(loc)
	tail.Write(pocEOCD(0xffff, 0xffffffff, 0xffffffff))
	if _, err := f.WriteAt(tail.Bytes(), dirOff); err != nil {
		t.Fatal(err)
	}

	if zr, err := zip.NewReader(f, size); err != nil || cap(zr.File) < int(recs) {
		t.Fatalf("setup: zip.NewReader should preallocate the declared %d records: err=%v", recs, err)
	}
	if err := CheckZip(f, size); !errors.Is(err, ErrArchiveTooManyEntries) {
		t.Fatalf("a zip64 count of %d over one entry was accepted: %v", recs, err)
	}
}

// Ordinary archives keep passing: Go's own zip64 writer at 70,000 entries
// (with a comment), and 100,001 entries are refused.
func TestZipCheckAcceptsOrdinaryZip64(t *testing.T) {
	var gw bytes.Buffer
	w := zip.NewWriter(&gw)
	for i := range 70000 {
		_, _ = w.Create(fmt.Sprintf("d/%d", i))
	}
	_ = w.SetComment("go writer zip64")
	_ = w.Close()
	if err := CheckZip(bytes.NewReader(gw.Bytes()), int64(gw.Len())); err != nil {
		t.Errorf("70,000 entries refused: %v", err)
	}
	gw.Reset()
	w = zip.NewWriter(&gw)
	for i := range 100001 {
		_, _ = w.Create(fmt.Sprintf("%d", i))
	}
	_ = w.Close()
	if err := CheckZip(bytes.NewReader(gw.Bytes()), int64(gw.Len())); err == nil {
		t.Error("100,001 entries not refused")
	}
}

// In a zip64 archive whose directory offset (taken as absolute) holds a valid
// header, archive/zip takes the fallback and reads from there — 150,000
// entries — although base+offset points at a directory of one. The zip64
// record's offset is what names that second start.
func TestZipCheckWalksTheZip64FallbackStart(t *testing.T) {
	var b bytes.Buffer
	const n = 150_000
	one := pocDirHeader("a", 0, nil)
	for range n {
		b.Write(one)
	}
	b.WriteString("XXXX") // ends archive/zip's walk from 0
	small := b.Len()
	b.Write(one)
	dirSize := b.Len() - small
	z64End := b.Len()
	z64 := make([]byte, 56)
	binary.LittleEndian.PutUint32(z64[0:], 0x06064b50)
	binary.LittleEndian.PutUint64(z64[4:], 44)
	binary.LittleEndian.PutUint64(z64[24:], n%65536)
	binary.LittleEndian.PutUint64(z64[32:], n%65536)
	binary.LittleEndian.PutUint64(z64[40:], uint64(dirSize))
	binary.LittleEndian.PutUint64(z64[48:], 0) // directory offset 0
	b.Write(z64)
	loc := make([]byte, 20)
	binary.LittleEndian.PutUint32(loc[0:], 0x07064b50)
	binary.LittleEndian.PutUint64(loc[8:], uint64(z64End))
	binary.LittleEndian.PutUint32(loc[16:], 1)
	b.Write(loc)
	b.Write(pocEOCD(0xffff, 0xffffffff, 0xffffffff))
	data := b.Bytes()

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(zr.File) != n {
		t.Fatalf("setup: archive/zip should take the fallback and read %d entries: err=%v", n, err)
	}
	if err := CheckZip(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrArchiveTooManyEntries) {
		t.Fatalf("the zip64 fallback start was not walked: %v", err)
	}
}

// A zip64 locator offset of 1<<63 or more is negative to archive/zip, which
// then ignores the zip64 record and reads the classic values — and every one
// of 131,071 entries. The check must follow it there, not give up.
func TestZipCheckFollowsANegativeZip64Locator(t *testing.T) {
	var b bytes.Buffer
	const n = 131071 // n % 65536 == 0xffff, the classic count
	one := pocDirHeader("a", 0, nil)
	for range n {
		b.Write(one)
	}
	dirSize := b.Len()
	loc := make([]byte, 20)
	binary.LittleEndian.PutUint32(loc[0:], 0x07064b50)
	binary.LittleEndian.PutUint64(loc[8:], 1<<63)
	binary.LittleEndian.PutUint32(loc[16:], 1)
	b.Write(loc)
	b.Write(pocEOCD(0xffff, uint32(dirSize+20), 0)) // base offset 0
	data := b.Bytes()

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(zr.File) != n {
		t.Fatalf("setup: archive/zip should read %d entries: %v", n, err)
	}
	if err := CheckZip(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrArchiveTooManyEntries) {
		t.Fatalf("a negative zip64 locator let %d entries through: %v", n, err)
	}
}

// Whatever the check can't locate a directory in is refused, not handed on:
// zip.NewReader rejects each of these too, and a gap between the two parsers
// is how the bypasses above worked.
func TestZipCheckRefusesWhatItCannotParse(t *testing.T) {
	good := emptyEntriesZip(t, 3, 0)
	end := bytes.LastIndex(good, []byte("PK\x05\x06"))
	badSize := append([]byte{}, good...)
	binary.LittleEndian.PutUint32(badSize[end+12:], uint32(len(good)+10)) // directory before the file start
	zip64Broken := func() []byte {
		z := append([]byte{}, emptyEntriesZip(t, 65536, 0)...)
		e := bytes.LastIndex(z, []byte("PK\x05\x06"))
		loc := e - 20
		binary.LittleEndian.PutUint64(z[loc+8:], 10) // points at no zip64 record
		return z
	}()
	for name, data := range map[string][]byte{
		"junk":                []byte("definitely not a zip archive at all"),
		"empty":               {},
		"truncated end":       good[:len(good)-5],
		"directory too big":   badSize,
		"broken zip64 record": zip64Broken,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
				t.Fatal("setup: archive/zip should reject it too")
			}
			if err := CheckZip(bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrNotAZip) {
				t.Fatalf("want ErrNotAZip, got %v", err)
			}
		})
	}
}

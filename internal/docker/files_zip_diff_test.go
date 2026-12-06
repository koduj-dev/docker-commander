package docker

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"testing"
)

// zipShape describes one structured, possibly hostile, zip layout.
type zipShape struct {
	prefix  int    // junk before the archive (a self-extractor stub)
	decoy   int    // 0 none, 1 a valid header at the start, 2 one only archive/zip rejects, 3 all n headers at the start and one in the declared directory
	n       int    // directory headers after the decoy
	dirOff  int    // 0 relative to the archive, 1 absolute, 2 zero
	z64     int    // 0 classic, 1 zip64 locator absolute, 2 locator relative, 3 locator >= 1<<63
	records uint64 // declared count: 0 means n (mod 65536 in the classic record)
}

func (s zipShape) build() []byte {
	var b bytes.Buffer
	b.Write(bytes.Repeat([]byte{'#'}, s.prefix))
	switch s.decoy {
	case 1:
		b.Write(pocDirHeader("d", 0, nil))
		b.WriteString("XXXX")
	case 2:
		b.Write(pocDirHeader("", 0xffffffff, []byte{0x01, 0x00, 0x00, 0x00}))
		b.WriteString("XXXX")
	}
	one := pocDirHeader("a", 0, nil)
	declared := s.n
	if s.decoy == 3 {
		for range s.n {
			b.Write(one)
		}
		b.WriteString("XXXX")
		declared = 1
	}
	dirStart := b.Len()
	for range declared {
		b.Write(one)
	}
	dirSize := b.Len() - dirStart
	var off uint64
	switch s.dirOff {
	case 0:
		off = uint64(dirStart - s.prefix)
	case 1:
		off = uint64(dirStart)
	}
	records := s.records
	if records == 0 {
		records = uint64(s.n)
	}
	if s.z64 == 0 {
		b.Write(pocEOCD(uint16(records), uint32(dirSize), uint32(off)))
		return b.Bytes()
	}
	z64At := b.Len()
	z64 := make([]byte, 56)
	binary.LittleEndian.PutUint32(z64[0:], 0x06064b50)
	binary.LittleEndian.PutUint64(z64[4:], 44)
	binary.LittleEndian.PutUint64(z64[24:], records)
	binary.LittleEndian.PutUint64(z64[32:], records)
	binary.LittleEndian.PutUint64(z64[40:], uint64(dirSize))
	binary.LittleEndian.PutUint64(z64[48:], off)
	b.Write(z64)
	loc := make([]byte, 20)
	binary.LittleEndian.PutUint32(loc[0:], 0x07064b50)
	switch s.z64 {
	case 1:
		binary.LittleEndian.PutUint64(loc[8:], uint64(z64At))
	case 2:
		binary.LittleEndian.PutUint64(loc[8:], uint64(z64At-s.prefix))
	case 3:
		binary.LittleEndian.PutUint64(loc[8:], 1<<63|uint64(z64At))
	}
	binary.LittleEndian.PutUint32(loc[16:], 1)
	b.Write(loc)
	if s.z64 == 3 {
		// archive/zip falls back to these classic values.
		b.Write(pocEOCD(0xffff, uint32(dirSize+56+20), uint32(off)))
	} else {
		b.Write(pocEOCD(0xffff, 0xffffffff, 0xffffffff))
	}
	return b.Bytes()
}

// A differential check against the real archive/zip: whenever zip.NewReader
// accepts one of these layouts with more File records (or capacity) than the
// limit, CheckZip must have refused it. A change in how the standard library
// locates or walks the directory shows up here.
func TestZipCheckAgreesWithArchiveZip(t *testing.T) {
	lowerZipLimits(t, 100, 64<<20)
	var shapes []zipShape
	for _, prefix := range []int{0, 37} {
		for _, decoy := range []int{0, 1, 2, 3} {
			for _, n := range []int{60, 140} {
				for dirOff := range 3 {
					for z64 := range 4 {
						for _, rec := range []uint64{0, 5, 1 << 40} {
							shapes = append(shapes, zipShape{prefix, decoy, n, dirOff, z64, rec})
						}
					}
				}
			}
		}
	}
	// Only past 65,536 entries can archive/zip accept more than the declared
	// count (it compares modulo 65536), which is what separates the walk from
	// the declared-count check: 65,576 entries declared as 40.
	for _, prefix := range []int{0, 37} {
		for _, decoy := range []int{0, 2, 3} {
			for dirOff := range 3 {
				for _, z64 := range []int{0, 1, 3} {
					shapes = append(shapes, zipShape{prefix, decoy, 65576, dirOff, z64, 40})
				}
			}
		}
	}

	var goAccepted, overLimit, checkAccepted int
	for _, s := range shapes {
		data := s.build()
		cerr := CheckZip(bytes.NewReader(data), int64(len(data)))
		if cerr == nil {
			checkAccepted++
		}
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			continue
		}
		goAccepted++
		if uint64(len(zr.File)) > MaxZipEntries || uint64(cap(zr.File)) > MaxZipEntries {
			overLimit++
			if cerr == nil {
				t.Errorf("%+v: archive/zip read %d entries (cap %d), CheckZip accepted it", s, len(zr.File), cap(zr.File))
			}
		}
	}
	// Guards the generator: a run where archive/zip rejects everything, or
	// where CheckZip refuses everything, proves nothing.
	t.Logf("%d shapes: archive/zip accepted %d (%d over the limit), CheckZip accepted %d", len(shapes), goAccepted, overLimit, checkAccepted)
	if goAccepted < 50 || overLimit < 20 || checkAccepted < 20 {
		t.Fatalf("the shapes no longer exercise both sides: accepted %d, over %d, check accepted %d", goAccepted, overLimit, checkAccepted)
	}
}

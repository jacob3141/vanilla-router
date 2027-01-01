// SPDX-License-Identifier: AGPL-3.0-or-later

package netboot

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"
)

const sector = 2048

var errISO = errors.New("not found in the image")

// isoFile opens a file of an ISO 9660 image. That is all the router needs from it, so no loop device has to be mounted.
func isoFile(r io.ReaderAt, path string) (io.Reader, error) {
	pvd := make([]byte, sector)
	if _, err := r.ReadAt(pvd, 16*sector); err != nil {
		return nil, err
	}
	if pvd[0] != 1 || string(pvd[1:6]) != "CD001" {
		return nil, errors.New("this is not an ISO image")
	}
	at, size := isoExtent(pvd[156:])
	parts := strings.Split(path, "/")
	for i, p := range parts {
		dir := i < len(parts)-1
		if size > 1<<20 {
			return nil, errISO
		}
		b := make([]byte, size)
		if _, err := r.ReadAt(b, at); err != nil {
			return nil, err
		}
		found := false
		for o := 0; o < len(b); {
			n := int(b[o])
			if n == 0 { // entries do not cross sectors
				o = (o/sector + 1) * sector
				continue
			}
			if n < 34 || o+n > len(b) || 33+int(b[o+32]) > n {
				return nil, errISO
			}
			e := b[o : o+n]
			name, _, _ := strings.Cut(string(e[33:33+int(e[32])]), ";")
			if strings.EqualFold(strings.TrimSuffix(name, "."), p) && (e[25]&2 != 0) == dir {
				at, size = isoExtent(e)
				found = true
				break
			}
			o += n
		}
		if !found {
			return nil, errISO
		}
	}
	return io.NewSectionReader(r, at, size), nil
}

func isoExtent(e []byte) (at, size int64) {
	return int64(binary.LittleEndian.Uint32(e[2:])) * sector, int64(binary.LittleEndian.Uint32(e[10:]))
}

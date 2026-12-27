// SPDX-License-Identifier: AGPL-3.0-or-later

package sys

import (
	"bytes"
	"testing"
)

func TestMagicPacket(t *testing.T) {
	p, err := magicPacket("00:00:5e:00:53:42")
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != 102 || !bytes.Equal(p[:6], bytes.Repeat([]byte{0xff}, 6)) || !bytes.Equal(p[96:], []byte{0x00, 0x00, 0x5e, 0x00, 0x53, 0x42}) {
		t.Errorf("magic packet wrong: %x", p)
	}
}

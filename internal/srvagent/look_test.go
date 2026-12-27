// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"strings"
	"testing"

	"vanilla-router/internal/servers"
)

func TestInhibitors(t *testing.T) {
	// As printed by systemd 259
	out := `{"type":"a(ssssuu)","data":[[["sleep","UPower","Pause device polling","delay",0,7392],["shutdown","Unattended Upgrades Shutdown","Stop ongoing upgrades","delay",0,3354],["sleep:shutdown","render","Frame 12","block",1000,99],["handle-power-key","x","y","block",0,1],["shutdown","y","z","block-weak",0,2]]]}`
	rs, err := parseInhibitors(out)
	if err != nil || len(rs) != 2 || rs[0] != (servers.Reason{Kind: "lock", Detail: "render: Frame 12"}) || rs[1].Detail != "y: z" {
		t.Errorf("%+v %v", rs, err)
	}
	if rs, err := parseInhibitors(`{"type":"a(ssssuu)","data":[[]]}`); err != nil || len(rs) != 0 {
		t.Errorf("no locks: %+v %v", rs, err)
	}
	for _, bad := range []string{"", "{}", `{"type":"s","data":["x"]}`, `{"type":"a(ssssuu)","data":[[["shutdown"]]]}`} {
		if _, err := parseInhibitors(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSessions(t *testing.T) {
	rs, err := parseSessions(`[{"session":"1","uid":1000,"user":"alice","class":"user"},{"session":"2","uid":1000,"user":"alice","class":"manager"},{"session":"3","user":"alice","class":"user"},{"session":"4","user":"root","class":"background"},{"session":"5","user":"bob","class":"user-early"}]`)
	if err != nil || len(rs) != 2 || rs[0].Detail != "alice" || rs[1].Detail != "bob" {
		t.Errorf("%+v %v", rs, err)
	}
	if rs, err := parseSessions("[]\n"); err != nil || len(rs) != 0 {
		t.Errorf("nobody: %+v %v", rs, err)
	}
	for _, bad := range []string{"", "No sessions.", `[{"user":"x"}]`} {
		if _, err := parseSessions(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSMB(t *testing.T) {
	out := `{"version":"4.23.6-Ubuntu","sessions":{"1":{}},"tcons":{},"open_files":{"/srv/.":{"service_path":"/srv","filename":"."},"/srv/a":{"service_path":"/srv","filename":"films"},"/srv/b":{"service_path":"/srv","filename":"films/a.mkv"}}}`
	n, err := parseSMB(out, func(p string) bool { return p == "/srv" || p == "/srv/films" })
	if err != nil || n != 1 {
		t.Errorf("%d %v", n, err)
	}
	if n, err := parseSMB(`{"version":"4","sessions":{}}`, nil); err != nil || n != 0 {
		t.Errorf("nothing open: %d %v", n, err)
	}
	for _, bad := range []string{"", "{}", "Can't open sessions"} {
		if _, err := parseSMB(bad, nil); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMdstat(t *testing.T) {
	v, b := parseMdstat(`Personalities : [raid1] [raid6]
md0 : active raid1 sda2[0] sdb2[1]
      104791040 blocks super 1.2 [2/2] [UU]

md1 : active raid5 sdc[0] sdd[1] sde[3]
      209582080 blocks level 5 [3/2] [UU_]
      [=>...................]  recovery =  5.2% (5456/104791) finish=8.1min

md2 : inactive sdf[0](S)
      976762584 blocks super 1.2

md3 : active raid1 sdg[0] sdh[1]
      1000 blocks [2/2] [UU]
      	resync=PENDING

unused devices: <none>
`)
	if len(v) != 4 || v[0].Bad || v[0].State != "active [UU]" || !v[1].Bad || !v[2].Bad || v[3].Bad {
		t.Errorf("%+v", v)
	}
	if len(b) != 1 || b[0].Detail != "md1: recovery" {
		t.Errorf("%+v", b)
	}
	if v, b := parseMdstat("Personalities : \nunused devices: <none>\n"); len(v)+len(b) != 0 {
		t.Error("arrays out of nowhere")
	}
}

func TestZpool(t *testing.T) {
	v, err := parseZpoolList("tank\tONLINE\t1000\t400\nold\tDEGRADED\t10\t5\n")
	if err != nil || len(v) != 2 || v[0].Bad || v[0].Free != 400 || !v[1].Bad {
		t.Errorf("%+v %v", v, err)
	}
	if v, err := parseZpoolList(""); err != nil || len(v) != 0 {
		t.Errorf("no pools: %+v %v", v, err)
	}
	if _, err := parseZpoolList("cannot open /dev/zfs"); err == nil {
		t.Error("error message accepted")
	}
	rs := parseZpoolStatus(strings.ReplaceAll(`  pool: tank
 state: ONLINE
  scan: scrub in progress since Sun Dec 13 00:24:01 2026
	1.0T / 2T scanned

  pool: old
 state: ONLINE
  scan: scrub repaired 0B in 01:00:00 with 0 errors on Sun Dec 13 01:24:01 2026

  pool: third
  scan: resilver in progress since Sun Dec 13 00:24:01 2026
`, "\r", ""))
	if len(rs) != 2 || rs[0].Detail != "tank: scrub" || rs[1].Detail != "third: resilver" {
		t.Errorf("%+v", rs)
	}
}

func TestUpdates(t *testing.T) {
	a, s := parseUpdates("Reading package lists...\nInst libc6 [2.43-1] (2.43-2 Ubuntu:26.04/resolute-security [amd64])\nInst vim [1] (2 Ubuntu:26.04/resolute-updates [amd64])\nConf vim (2)\n")
	if a != 2 || s != 1 {
		t.Errorf("%d %d", a, s)
	}
}

func TestBtrfsErrors(t *testing.T) {
	if n := btrfsErrors("[/dev/sda].write_io_errs    0\n[/dev/sda].read_io_errs     3\n[/dev/sda].corruption_errs  1\n"); n != 4 {
		t.Errorf("%d", n)
	}
}

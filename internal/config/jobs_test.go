// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestJobFolder(t *testing.T) {
	for p, ok := range map[string]bool{"/srv/jobs": true, "/tank/jobs": true, "/mnt/a/b": true, "/srv": false, "/etc/x": false, "/var/lib/docker": false,
		"/home/me": false, "/srv/../etc": false, "srv/jobs": false, "/srv/a:b": false, "/srv/a b": false, "/srv/jobs/": false} {
		if err := CheckJobFolder(p); (err == nil) != ok {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, x := range []struct {
		a, b string
		want bool
	}{{"/srv/a", "/srv/a", true}, {"/srv/a", "/srv/a/b", true}, {"/srv/a/b", "/srv/a", true}, {"/srv/a", "/srv/ab", false}} {
		if Overlap(x.a, x.b) != x.want {
			t.Errorf("overlap %s %s", x.a, x.b)
		}
	}
}

func TestValidateJobs(t *testing.T) {
	c := &Config{Servers: []Server{{ID: "server0001", Jobs: &ServerJobs{Folder: "/srv/jobs", Parallel: 1}}, {ID: "server0002"}}}
	good := Job{ID: "abcdefgh12", Name: "Build", Server: "server0001", Kind: JobProgram, Command: "make"}
	check := func(f func(*Job)) string {
		j := good
		f(&j)
		c.Jobs = []Job{j}
		v := &validator{}
		c.validateJobs(v)
		return v.errs.Error()
	}
	if got := check(func(*Job) {}); got != "" {
		t.Errorf("valid job refused: %s", got)
	}
	for want, f := range map[string]func(*Job){
		"name":    func(j *Job) { j.Name = "" },
		"server":  func(j *Job) { j.Server = "server0002" },
		"kind":    func(j *Job) { j.Kind = "vm" },
		"command": func(j *Job) { j.Command = " " },
		"image":   func(j *Job) { j.Kind, j.Image = JobContainer, "--privileged" },
		"memory":  func(j *Job) { j.Memory = 1 },
		"timeout": func(j *Job) { j.Timeout = -1 },
		"time":    func(j *Job) { j.Schedule = true },
		"docker":  func(j *Job) { j.Kind, j.Image, j.Command = JobContainer, "debian", "" },
	} {
		if want == "docker" {
			want = "containers"
		}
		if got := check(f); !strings.Contains(got, want) {
			t.Errorf("%s: got %q", want, got)
		}
	}
}

func TestSplitArgs(t *testing.T) {
	got, err := SplitArgs(`a 'b c' "d \"e" f\ g '' ` + "\n h")
	if err != nil || !slices.Equal(got, []string{"a", "b c", `d "e`, "f g", "", "h"}) {
		t.Errorf("%q %v", got, err)
	}
	for _, s := range []string{`'a`, `"a`, `a\`} {
		if _, err := SplitArgs(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

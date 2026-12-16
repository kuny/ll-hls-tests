package main

import (
	"slices"
	"strings"
	"testing"
)

func TestLoadSettingsValidation(t *testing.T) {
	t.Setenv("VIDEO_WIDTH", "1281")
	if _, err := loadSettings(); err == nil || !strings.Contains(err.Error(), "even") {
		t.Fatalf("odd width accepted: %v", err)
	}
	t.Setenv("VIDEO_WIDTH", "1280")
	t.Setenv("VIDEO_FPS", "999")
	if _, err := loadSettings(); err == nil || !strings.Contains(err.Error(), "VIDEO_FPS") {
		t.Fatalf("fps out of range accepted: %v", err)
	}
	t.Setenv("VIDEO_FPS", "30; rm -rf /")
	if _, err := loadSettings(); err == nil {
		t.Fatal("non-integer accepted")
	}
	t.Setenv("VIDEO_FPS", "")
	t.Setenv("KEYFRAME_INTERVAL_SEC", "11")
	if _, err := loadSettings(); err == nil || !strings.Contains(err.Error(), "KEYFRAME_INTERVAL_SEC") {
		t.Fatalf("keyframe out of range accepted: %v", err)
	}
	t.Setenv("KEYFRAME_INTERVAL_SEC", "")
	s, err := loadSettings()
	if err != nil || s.FPS != 30 || s.Width != 1280 || s.Height != 720 || s.KeyframeSec != 1 || s.SnapshotInterval != 1 {
		t.Fatalf("defaults: %+v %v", s, err)
	}
}

func TestCommands(t *testing.T) {
	s := settings{Width: 1280, Height: 720, FPS: 30, KeyframeSec: 1, SnapshotInterval: 1}
	a := publisherCommand(s, 1)
	if a.Args[len(a.Args)-1] != rtspURL || !slices.Contains(a.Args, "-bf") || !slices.Contains(a.Args, "testsrc2=size=1280x720:rate=30") {
		t.Fatalf("publisher args: %v", a.Args)
	}
	i := slices.Index(a.Args, "-rtsp_transport")
	if i < 0 || a.Args[i+1] != "tcp" {
		t.Fatal("publisher must use RTSP over TCP")
	}
	b := snapshotCommand(s)
	// FFmpeg B の入力は必ず MediaMTX の RTSP
	in := slices.Index(b.Args, "-i")
	if in < 0 || b.Args[in+1] != "rtsp://mediamtx:8554/test" {
		t.Fatalf("snapshot input must be the MediaMTX RTSP stream: %v", b.Args)
	}
	for _, want := range []string{"-y", "-atomic_writing", "-update", "fps=1/1", snapshotPath} {
		if !slices.Contains(b.Args, want) {
			t.Fatalf("snapshot args missing %q: %v", want, b.Args)
		}
	}
	j := slices.Index(b.Args, "-rtsp_transport")
	if j < 0 || j > in || b.Args[j+1] != "tcp" {
		t.Fatal("snapshot must read RTSP over TCP")
	}
}

func TestPublisherKeyframeInterval(t *testing.T) {
	s := settings{Width: 1280, Height: 720, FPS: 30, SnapshotInterval: 1}
	for sec, gop := range map[int]string{1: "30", 5: "150", 10: "300"} {
		a := publisherCommand(s, sec)
		g, k := slices.Index(a.Args, "-g"), slices.Index(a.Args, "-keyint_min")
		if g < 0 || k < 0 || a.Args[g+1] != gop || a.Args[k+1] != gop {
			t.Fatalf("%ds: -g/-keyint_min = %v, want %s", sec, a.Args, gop)
		}
		if i := slices.Index(a.Args, "-sc_threshold"); i < 0 || a.Args[i+1] != "0" {
			t.Fatalf("scene-cut keyframes must be disabled: %v", a.Args)
		}
	}
}

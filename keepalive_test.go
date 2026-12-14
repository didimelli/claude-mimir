package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

func TestKeepaliveForwardsAnActiveStreamExactly(t *testing.T) {
	in := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	stats := &kaStats{}
	k := newKeepaliveBody(io.NopCloser(strings.NewReader(in)), time.Second, time.Minute, stats)
	out, err := io.ReadAll(k)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != in {
		t.Errorf("stream changed:\n%q", out)
	}
	if pings, _, timedOut := stats.snapshot(); pings != 0 || timedOut {
		t.Errorf("pings %d timedOut %v on an active stream", pings, timedOut)
	}
}

func TestKeepalivePingsDuringUpstreamSilence(t *testing.T) {
	pr, pw := io.Pipe()
	stats := &kaStats{}
	k := newKeepaliveBody(pr, 20*time.Millisecond, time.Second, stats)
	defer k.Close()
	go func() {
		_, _ = pw.Write([]byte("event: message_start\ndata: {}\n\n"))
		time.Sleep(90 * time.Millisecond)
		_, _ = pw.Write([]byte("event: message_stop\ndata: {}\n\n"))
		_ = pw.Close()
	}()
	out, err := io.ReadAll(k)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "message_start") || !strings.Contains(s, "message_stop") {
		t.Errorf("lost upstream events:\n%s", s)
	}
	if strings.Count(s, "event: ping\ndata: {\"type\":\"ping\"}\n\n") < 1 {
		t.Errorf("no ping during 90ms of silence:\n%s", s)
	}
	pings, maxIdle, timedOut := stats.snapshot()
	if pings < 1 || timedOut || maxIdle < 60*time.Millisecond {
		t.Errorf("pings %d maxIdle %v timedOut %v", pings, maxIdle, timedOut)
	}
}

func TestKeepaliveGivesUpAfterIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	stats := &kaStats{}
	k := newKeepaliveBody(pr, 10*time.Millisecond, 40*time.Millisecond, stats)
	defer k.Close()
	go func() {
		_, _ = pw.Write([]byte("event: message_start\ndata: {}\n\n"))
		time.Sleep(500 * time.Millisecond)
		_ = pw.Close()
	}()
	t0 := time.Now()
	out, err := io.ReadAll(k)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(t0); elapsed > 400*time.Millisecond {
		t.Fatalf("stream was not cut at the idle timeout: %v", elapsed)
	}
	s := string(out)
	if !strings.Contains(s, "message_start") || !strings.Contains(s, "event: error\n") || !strings.Contains(s, `"type":"api_error"`) {
		t.Errorf("missing upstream event or error event:\n%s", s)
	}
	errAt := strings.Index(s, "event: error\n")
	if errAt < 0 || strings.Contains(s[errAt:], "event: ping") {
		t.Errorf("ping sent after the timeout error:\n%s", s)
	}
	if _, _, timedOut := stats.snapshot(); !timedOut {
		t.Error("timeout not recorded")
	}
}

func TestKeepaliveCloseUnblocksRead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	k := newKeepaliveBody(pr, time.Hour, time.Hour, &kaStats{})
	got := make(chan error, 1)
	go func() {
		_, err := k.Read(make([]byte, 64))
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = k.Close()
	select {
	case err := <-got:
		if err != io.ErrClosedPipe && err != io.EOF {
			t.Fatalf("Read returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read stayed blocked after Close")
	}
}

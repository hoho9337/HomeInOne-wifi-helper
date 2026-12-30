package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

type relayLog struct {
	mu     sync.Mutex
	writes []bool
	failOn bool
}

func (r *relayLog) write(_ string, on bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if on && r.failOn {
		return errors.New("tool failed")
	}
	r.writes = append(r.writes, on)
	return nil
}

func (r *relayLog) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.writes...)
}

func setupDoor(t *testing.T, gpio string, pulseMs int) *relayLog {
	t.Helper()
	rl := &relayLog{}
	oldGPIO, oldPulse, oldWrite := doorRelayGPIO, doorPulseMs, doorRelayWrite
	doorRelayGPIO, doorPulseMs, doorRelayWrite = gpio, pulseMs, rl.write
	doorPulsing = false
	t.Cleanup(func() {
		// Let a running pulse finish before the globals go back.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			doorMu.Lock()
			busy := doorPulsing
			doorMu.Unlock()
			if !busy {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		doorRelayGPIO, doorPulseMs, doorRelayWrite = oldGPIO, oldPulse, oldWrite
	})
	return rl
}

func post(h http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/door/open", nil))
	return w
}

func equal(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDoorOpenNotConfigured(t *testing.T) {
	rl := setupDoor(t, "", 200)
	if w := post(doorOpenHandler); w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if got := rl.snapshot(); len(got) != 0 {
		t.Fatalf("an unconfigured relay was written: %v", got)
	}
}

func TestDoorOpenRejectsBadGPIOName(t *testing.T) {
	rl := setupDoor(t, "gpio1; reboot", 200)
	if w := post(doorOpenHandler); w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	doorRelayInit()
	if got := rl.snapshot(); len(got) != 0 {
		t.Fatalf("a bad gpio name was written: %v", got)
	}
}

func TestDoorOpenPulsesOnThenOff(t *testing.T) {
	rl := setupDoor(t, "gpio1", 200)
	if w := post(doorOpenHandler); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if got := rl.snapshot(); !equal(got, []bool{true}) {
		t.Fatalf("right after the request: %v, want [on]", got)
	}
	time.Sleep(450 * time.Millisecond)
	if got := rl.snapshot(); !equal(got, []bool{true, false}) {
		t.Fatalf("after the pulse: %v, want [on off]", got)
	}
}

func TestDoorOpenSecondTapDoesNotExtend(t *testing.T) {
	rl := setupDoor(t, "gpio1", 300)
	post(doorOpenHandler)
	time.Sleep(150 * time.Millisecond)
	if w := post(doorOpenHandler); w.Code != http.StatusOK {
		t.Fatalf("second tap status = %d, want 200", w.Code)
	}
	time.Sleep(300 * time.Millisecond) // 450 ms after the first tap
	if got := rl.snapshot(); !equal(got, []bool{true, false}) {
		t.Fatalf("writes = %v, want one pulse [on off] ended on the first tap's clock", got)
	}
}

func TestDoorOpenToolFailureLeavesContactOpen(t *testing.T) {
	rl := setupDoor(t, "gpio1", 200)
	rl.failOn = true
	if w := post(doorOpenHandler); w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	if got := rl.snapshot(); !equal(got, []bool{false}) {
		t.Fatalf("writes = %v, want a forced [off]", got)
	}
	doorMu.Lock()
	busy := doorPulsing
	doorMu.Unlock()
	if busy {
		t.Fatal("a failed open left the relay marked as pulsing")
	}
}

func TestDoorRelayInitAndShutdownForceOff(t *testing.T) {
	rl := setupDoor(t, "gpio1", 200)
	doorRelayInit()
	doorRelayShutdown()
	if got := rl.snapshot(); !equal(got, []bool{false, false}) {
		t.Fatalf("writes = %v, want [off off]", got)
	}
}

func TestClampDoorPulse(t *testing.T) {
	for in, want := range map[int]int{0: 200, 199: 200, 1000: 1000, 5000: 5000, 60000: 5000} {
		if got := clampDoorPulse(in); got != want {
			t.Errorf("clampDoorPulse(%d) = %d, want %d", in, got, want)
		}
	}
}

// What yf_Interface v1.0.0 printed on a YF-030B (2026-12-30).
const (
	yfOutWritten = "cmd[set_gpio]  commond type = 0 \n===========open open_gpio_device suss fd:3======== \n"
	yfOutNoOpen  = "cmd[set_gpio]  commond type = 0 \nopen_gpio_device error \n set GPIO [gpio1] error !!!!!!!!!!!! \n"
)

func exitWith(t *testing.T, code int) error {
	t.Helper()
	return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
}

func TestYfWriteError(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		err     error
		wantErr bool
	}{
		{"written, the tool exits 1", yfOutWritten, exitWith(t, 1), false},
		{"written, exit 0", yfOutWritten, nil, false},
		{"device not opened, exit 255", yfOutNoOpen, exitWith(t, 255), true},
		{"error text with exit 1", yfOutNoOpen, exitWith(t, 1), true},
		{"error text with exit 0", yfOutNoOpen, nil, true},
		{"no error text, exit 2", yfOutWritten, exitWith(t, 2), true},
		{"the tool did not run", "", errors.New("exec: not found"), true},
	}
	for _, c := range cases {
		if got := yfWriteError(c.out, c.err); (got != nil) != c.wantErr {
			t.Errorf("%s: got %v, want an error: %v", c.name, got, c.wantErr)
		}
	}
}

// The whole path with a stand-in for the vendor tool that answers as it does.
func TestYfSetGPIOWithTheToolsRealAnswers(t *testing.T) {
	dir := t.TempDir()
	tool := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	saved := yfInterface
	defer func() { yfInterface = saved }()

	yfInterface = tool("written", "echo '===========open open_gpio_device suss fd:3========'\nexit 1\n")
	if err := yfSetGPIO("gpio1", true); err != nil {
		t.Fatalf("a write that worked was taken for a failure: %v", err)
	}
	yfInterface = tool("no-open", "echo 'open_gpio_device error'\necho ' set GPIO [gpio1] error !!!!!!!!!!!!'\nexit 255\n")
	if err := yfSetGPIO("gpio1", true); err == nil {
		t.Fatal("a write that failed was taken for a success")
	}
	yfInterface = filepath.Join(dir, "missing")
	if err := yfSetGPIO("gpio1", true); err == nil {
		t.Fatal("a missing tool was taken for a success")
	}
}

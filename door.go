// Door relay: the panel's own dry contact, pulsed to open a door.
//
// Some sites have no door relay the doorphone can drive: the resident taps
// 문열림 on the wallpad and a relay built into the panel closes a contact on
// the door's 연동기 for a moment. The kiosk UI can't touch GPIO (browser, in a
// container, and /dev/yfctl is root-only), so it rides this socket like wifi
// and the backlight: Caddy forwards /api/door/* here with only /api stripped.
//
// The only operation is a PULSE, never on/off. A door contact left closed is
// a door left open, so nothing a caller sends can hold it: the pulse length is
// the panel's own setting, a second request during a pulse does not extend it,
// and the contact is forced open when this daemon starts and when it stops
// (a crash mid-pulse is restarted by systemd within seconds).
//
// Off unless HIO_DOOR_RELAY_GPIO names the output (setup-pad.sh writes it to
// /etc/hio/door-relay.env for sites whose spec says sip_door_open: relay), so
// a panel without a door relay never drives a pin by accident.
//
// The output goes through the vendor tool. On the YF-030B each gpioN is ONE
// pin and `get_gpio` turns it into an input, which would release the relay, so
// this file only ever writes.

package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultDoorPulseMs = 1000
	minDoorPulseMs     = 200
	maxDoorPulseMs     = 5000
)

var (
	doorRelayGPIO = strings.TrimSpace(envOr("HIO_DOOR_RELAY_GPIO", ""))
	doorPulseMs   = clampDoorPulse(envInt("HIO_DOOR_RELAY_PULSE_MS", defaultDoorPulseMs))
	yfInterface   = envOr("HIO_YF_INTERFACE", "/usr/bin/yf_Interface")

	doorGPIOName = regexp.MustCompile(`^[A-Za-z0-9_]{1,16}$`)

	doorMu      sync.Mutex
	doorPulsing bool
	// How the contact is switched; tests replace it.
	doorRelayWrite = yfSetGPIO
)

type DoorStatus struct {
	Configured bool `json:"configured"`
	PulseMs    int  `json:"pulse_ms"`
}

type DoorOpened struct {
	OK      bool `json:"ok"`
	PulseMs int  `json:"pulse_ms"`
}

func doorConfigured() bool {
	return doorGPIOName.MatchString(doorRelayGPIO)
}

// doorRelayInit forces the contact open at start: if the daemon died (or the
// panel lost power) mid-pulse, this is what lets go of the door.
func doorRelayInit() {
	if doorRelayGPIO != "" && !doorConfigured() {
		log.Printf("warn: HIO_DOOR_RELAY_GPIO=%q is not a gpio name, door relay disabled", doorRelayGPIO)
		return
	}
	if !doorConfigured() {
		return
	}
	if err := doorRelayOff(); err != nil {
		log.Printf("warn: door relay %s: could not force it off at start: %v", doorRelayGPIO, err)
		return
	}
	log.Printf("door relay on %s, pulse %d ms", doorRelayGPIO, doorPulseMs)
}

// doorRelayShutdown waits out nothing: stopping the daemon must not leave the
// contact closed for the rest of a pulse nobody is timing any more.
func doorRelayShutdown() {
	if !doorConfigured() {
		return
	}
	if err := doorRelayOff(); err != nil {
		log.Printf("warn: door relay %s: could not force it off at stop: %v", doorRelayGPIO, err)
	}
}

func doorStatusHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, DoorStatus{Configured: doorConfigured(), PulseMs: doorPulseMs})
}

func doorOpenHandler(w http.ResponseWriter, _ *http.Request) {
	if !doorConfigured() {
		http.Error(w, "door relay not configured", http.StatusNotFound)
		return
	}
	doorMu.Lock()
	if doorPulsing {
		// Already open: a second tap must not stretch the pulse.
		doorMu.Unlock()
		writeJSON(w, DoorOpened{OK: true, PulseMs: doorPulseMs})
		return
	}
	if err := doorRelayWrite(doorRelayGPIO, true); err != nil {
		doorMu.Unlock()
		// Whatever the tool did, do not leave the contact in doubt.
		_ = doorRelayOff()
		writeErr(w, fmt.Errorf("door relay on: %w", err))
		return
	}
	doorPulsing = true
	doorMu.Unlock()

	go func() {
		time.Sleep(time.Duration(doorPulseMs) * time.Millisecond)
		// Keep at it: until this write lands the door is being held open, and
		// no new pulse is accepted meanwhile.
		for {
			err := doorRelayOff()
			if err == nil {
				break
			}
			log.Printf("error: door relay %s still ON after the pulse: %v", doorRelayGPIO, err)
			time.Sleep(time.Second)
		}
		doorMu.Lock()
		doorPulsing = false
		doorMu.Unlock()
	}()
	log.Printf("door relay %s pulsed %d ms", doorRelayGPIO, doorPulseMs)
	writeJSON(w, DoorOpened{OK: true, PulseMs: doorPulseMs})
}

// doorRelayOff opens the contact, trying a few times: this is the write that
// must not be lost.
func doorRelayOff() error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = doorRelayWrite(doorRelayGPIO, false); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

func yfSetGPIO(name string, on bool) error {
	value := "0"
	if on {
		value = "1"
	}
	out, err := exec.Command(yfInterface, "set_gpio", name, value).CombinedOutput()
	if werr := yfWriteError(string(out), err); werr != nil {
		return fmt.Errorf("%s set_gpio %s %s: %w (%s)", yfInterface, name, value, werr, strings.TrimSpace(string(out)))
	}
	return nil
}

// yfWriteError says whether a run of the vendor tool failed to switch the
// output. Its exit status alone does not: yf_Interface v1.0.0 (2025-12-13)
// exits 1 after a write that reached the driver, and 255 with "... error" lines
// when it could not open /dev/yfctl (read on a YF-030B, 2026-12-30: every pulse
// was refused and the contact let go again at once, because success looked
// like a failure). So: the tool must have run, must not say "error", and must
// have exited 0 or 1.
func yfWriteError(out string, err error) error {
	if strings.Contains(strings.ToLower(out), "error") {
		if err != nil {
			return err
		}
		return errors.New("the tool reported an error")
	}
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	return err
}

func clampDoorPulse(ms int) int {
	if ms < minDoorPulseMs {
		return minDoorPulseMs
	}
	if ms > maxDoorPulseMs {
		return maxDoorPulseMs
	}
	return ms
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(envOr(key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("warn: %s=%q is not a number, using %d", key, v, def)
		return def
	}
	return n
}

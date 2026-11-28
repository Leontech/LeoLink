//go:build windows

package main

// Global keyboard shortcuts (agent): RegisterHotKey on its own thread with a message loop. Meant for a mouse
// button with a shortcut assigned in its software (e.g. the gesture button of a Logitech MX Master in Logi Options+:
// click / up / down each with its own shortcut).

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unsafe"
)

var (
	procRegisterHotKey    = user32.NewProc("RegisterHotKey")
	procUnregisterHotKey  = user32.NewProc("UnregisterHotKey")
	procPostThreadMessage = user32.NewProc("PostThreadMessageW")
	procGetCurrentThread  = kernel32.NewProc("GetCurrentThreadId")
)

const (
	modAlt      = 0x1
	modControl  = 0x2
	modShift    = 0x4
	modWin      = 0x8
	modNoRepeat = 0x4000
	wmHotkey    = 0x0312
	wmQuit      = 0x0012
)

// parseHotkey: "Ctrl+Alt+Shift+D", "Ctrl+Shift+F13", "Win+Alt+5" → modifiers, virtual key.
func parseHotkey(s string) (mods, vk uint32, err error) {
	parts := strings.Split(strings.ToUpper(strings.ReplaceAll(s, " ", "")), "+")
	for i, p := range parts {
		last := i == len(parts)-1
		switch {
		case p == "CTRL" || p == "CONTROL":
			mods |= modControl
		case p == "ALT":
			mods |= modAlt
		case p == "SHIFT":
			mods |= modShift
		case p == "WIN":
			mods |= modWin
		case last && len(p) == 1 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= '0' && p[0] <= '9'):
			vk = uint32(p[0])
		case last && len(p) >= 2 && p[0] == 'F':
			var n int
			if _, e := fmt.Sscanf(p[1:], "%d", &n); e == nil && n >= 1 && n <= 24 {
				vk = 0x70 + uint32(n-1)
			}
		case last && p == "SPACE":
			vk = 0x20
		case last && p == "PAUSE":
			vk = 0x13
		case last && (p == "KALKULAČKA" || p == "KALKULACKA" || p == "CALCULATOR" || p == "CALC" || p == "LAUNCH_APP2"):
			vk = 0xB7 // VK_LAUNCH_APP2 – the calculator key on multimedia keyboards
		case last && (p == "MAIL" || p == "LAUNCH_MAIL"):
			vk = 0xB4
		case last && (p == "MŮJPOČÍTAČ" || p == "LAUNCH_APP1"):
			vk = 0xB6
		}
	}
	if vk == 0 {
		return 0, 0, fmt.Errorf(T("zkratka „%s“: chybí klávesa (A–Z, 0–9, F1–F24, Kalkulačka)"), s)
	}
	return mods, vk, nil
}

// Hotkeys registers the shortcuts (empty ones are skipped) and calls fn(index) when one is pressed.
// stop unregisters them.
func (*winSys) Hotkeys(keys []string, fn func(i int)) (func(), error) {
	type reg struct {
		mods, vk uint32
	}
	regs := map[int]reg{}
	var errs []string
	for i, k := range keys {
		if strings.TrimSpace(k) == "" {
			continue
		}
		m, v, err := parseHotkey(k)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		regs[i] = reg{m, v}
	}
	tid := make(chan uintptr, 1)
	failed := make(chan string, len(regs))
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		id, _, _ := procGetCurrentThread.Call()
		for i, r := range regs {
			if ok, _, _ := procRegisterHotKey.Call(0, uintptr(i+1), uintptr(r.mods|modNoRepeat), uintptr(r.vk)); ok == 0 {
				failed <- keys[i]
			}
		}
		close(failed)
		tid <- id
		var msg struct {
			Hwnd    uintptr
			Message uint32
			WParam  uintptr
			LParam  uintptr
			Time    uint32
			Pt      struct{ X, Y int32 }
		}
		for {
			r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			if msg.Message == wmHotkey {
				go fn(int(msg.WParam) - 1)
			}
		}
		for i := range regs {
			procUnregisterHotKey.Call(0, uintptr(i+1))
		}
	}()
	for k := range failed {
		errs = append(errs, fmt.Sprintf(T("zkratku „%s“ už používá jiný program"), k))
	}
	id := <-tid
	stop := func() { procPostThreadMessage.Call(id, wmQuit, 0, 0) }
	if len(errs) > 0 {
		return stop, errors.New(strings.Join(errs, "; "))
	}
	return stop, nil
}

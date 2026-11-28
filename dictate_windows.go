//go:build windows

package main

// Dictation into Claude Desktop (agent, in the user's session). Claude Desktop for Windows has no keyboard
// shortcut for dictation, so LeoLink presses its buttons through Windows UI Automation – like a mouse click,
// but without moving the mouse (InvokePattern). Nothing in Claude's data is touched.
//
//   start   – the microphone button under the message box ("Listening…" appears)
//   confirm – the ✓ button next to ✕ while listening (the text goes into the message box), then optionally send
//   cancel  – the ✕ button while listening
//   toggle  – listening ? confirm : start (one button on the Zigbee remote does both)
//   dump    – writes all buttons of the Claude window to the agent log (to find their names after a Claude update)
//
// The buttons are looked for by their accessible name (English and Czech candidates); while listening the ✓
// is also found as the button right of ✕. For each name the bottom-most button wins – the message box is at
// the bottom, the chat above has its own "copy", "read aloud" … buttons.

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	oleaut32               = windows.NewLazySystemDLL("oleaut32.dll")
	procSysFreeString      = oleaut32.NewProc("SysFreeString")
	procCoUninitialize     = ole32.NewProc("CoUninitialize")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible    = user32.NewProc("IsWindowVisible")
	procIsIconic           = user32.NewProc("IsIconic")
	procShowWindow         = user32.NewProc("ShowWindow")
	procGetWindowRect      = user32.NewProc("GetWindowRect")
	procGetClassName       = user32.NewProc("GetClassNameW")
	procGetWindowTextLen   = user32.NewProc("GetWindowTextLengthW")
	procSendInput          = user32.NewProc("SendInput")
	procBringWindowToTop   = user32.NewProc("BringWindowToTop")
	procSetThreadDpiCtx    = user32.NewProc("SetThreadDpiAwarenessContext")
)

var (
	clsidCUIAutomation = windows.GUID{Data1: 0xff48dba4, Data2: 0x60ef, Data3: 0x4201, Data4: [8]byte{0xaa, 0x87, 0x54, 0x10, 0x3e, 0xef, 0x59, 0x4e}}
	iidIUIAutomation   = windows.GUID{Data1: 0x30cbe57d, Data2: 0xd9d0, Data3: 0x452a, Data4: [8]byte{0xab, 0x13, 0x7a, 0xc5, 0xac, 0x48, 0x25, 0xee}}
)

const (
	uiaControlTypePropertyID = 30003
	uiaButtonControlTypeID   = 50000
	uiaInvokePatternID       = 10000
	treeScopeDescendants     = 4
	clsctxInprocServer       = 0x1
	vtI4                     = 3
)

// candidate names (lower case, "contains"); first match wins, in this order
var (
	dictMicNames     = []string{"dictat", "diktov", "microphone", "mikrofon", "speech to text", "voice input", "hlasov"}
	dictConfirmNames = []string{"confirm", "accept", "done", "finish", "stop dictat", "stop recording", "insert", "potvrd", "hotovo", "dokonč", "vložit"}
	dictCancelNames  = []string{"cancel", "discard", "zrušit", "zahodit"}
	dictSendNames    = []string{"send message", "send", "odeslat"}
)

type rect struct{ L, T, R, B int32 }

func (r rect) cx() int32 { return (r.L + r.R) / 2 }
func (r rect) cy() int32 { return (r.T + r.B) / 2 }

type uiButton struct {
	el      uintptr // IUIAutomationElement (AddRef'd, released by release())
	name    string
	autoID  string
	r       rect
	enabled bool
}

// ---------------------------------------------------------------------------
// minimal COM calls through the vtable

// ptrOf: a COM pointer returned by Windows (outside the Go heap) as unsafe.Pointer.
func ptrOf(u uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&u)) }

func uiaCall(obj uintptr, idx int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(ptrOf(obj))
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

func uiaRelease(obj uintptr) {
	if obj != 0 {
		uiaCall(obj, 2)
	}
}

func bstrToString(b uintptr) string {
	if b == 0 {
		return ""
	}
	defer procSysFreeString.Call(b)
	return windows.UTF16PtrToString((*uint16)(ptrOf(b)))
}

// IUIAutomation vtable: 6 ElementFromHandle, 23 CreatePropertyCondition
// IUIAutomationElement: 6 FindAll, 16 GetCurrentPattern, 23 get_CurrentName, 28 get_CurrentIsEnabled,
//                       29 get_CurrentAutomationId, 43 get_CurrentBoundingRectangle
// IUIAutomationElementArray: 3 get_Length, 4 GetElement; IUIAutomationInvokePattern: 3 Invoke

type uia struct{ auto uintptr }

func newUIA() (*uia, error) {
	var p uintptr
	hr := func() uintptr {
		r, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidCUIAutomation)), 0, clsctxInprocServer,
			uintptr(unsafe.Pointer(&iidIUIAutomation)), uintptr(unsafe.Pointer(&p)))
		return r
	}()
	if hr != 0 || p == 0 {
		return nil, fmt.Errorf("UI Automation: CoCreateInstance 0x%08x", uint32(hr))
	}
	return &uia{auto: p}, nil
}

func (u *uia) close() { uiaRelease(u.auto) }

func (u *uia) buttons(hwnd uintptr) ([]uiButton, error) {
	var root uintptr
	if hr := uiaCall(u.auto, 6, hwnd, uintptr(unsafe.Pointer(&root))); hr != 0 || root == 0 {
		return nil, fmt.Errorf("ElementFromHandle 0x%08x", uint32(hr))
	}
	defer uiaRelease(root)
	// VARIANT (16 bytes): vt at 0, value at 8 – passed by reference on x64
	var v [2]uint64
	*(*uint16)(unsafe.Pointer(&v[0])) = vtI4
	*(*int32)(unsafe.Pointer(&v[1])) = uiaButtonControlTypeID
	var cond uintptr
	if hr := uiaCall(u.auto, 23, uiaControlTypePropertyID, uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&cond))); hr != 0 || cond == 0 {
		return nil, fmt.Errorf("CreatePropertyCondition 0x%08x", uint32(hr))
	}
	defer uiaRelease(cond)
	var arr uintptr
	if hr := uiaCall(root, 6, treeScopeDescendants, cond, uintptr(unsafe.Pointer(&arr))); hr != 0 || arr == 0 {
		return nil, fmt.Errorf("FindAll 0x%08x", uint32(hr))
	}
	defer uiaRelease(arr)
	var n int32
	uiaCall(arr, 3, uintptr(unsafe.Pointer(&n)))
	out := make([]uiButton, 0, n)
	for i := int32(0); i < n; i++ {
		var el uintptr
		if uiaCall(arr, 4, uintptr(i), uintptr(unsafe.Pointer(&el))) != 0 || el == 0 {
			continue
		}
		b := uiButton{el: el}
		var bs uintptr
		if uiaCall(el, 23, uintptr(unsafe.Pointer(&bs))) == 0 {
			b.name = strings.TrimSpace(bstrToString(bs))
		}
		bs = 0
		if uiaCall(el, 29, uintptr(unsafe.Pointer(&bs))) == 0 {
			b.autoID = bstrToString(bs)
		}
		var en int32
		if uiaCall(el, 28, uintptr(unsafe.Pointer(&en))) == 0 {
			b.enabled = en != 0
		}
		var rd [4]float64 // UiaRect: left, top, width, height (doubles)
		if uiaCall(el, 43, uintptr(unsafe.Pointer(&rd))) == 0 {
			b.r = rect{int32(rd[0]), int32(rd[1]), int32(rd[0] + rd[2]), int32(rd[1] + rd[3])}
		}
		out = append(out, b)
	}
	return out, nil
}

func releaseButtons(bs []uiButton) {
	for _, b := range bs {
		uiaRelease(b.el)
	}
}

func invoke(b uiButton) error {
	var pat uintptr
	if hr := uiaCall(b.el, 16, uiaInvokePatternID, uintptr(unsafe.Pointer(&pat))); hr != 0 || pat == 0 {
		return fmt.Errorf(T("tlačítko „%s“ nejde stisknout (0x%08x)"), b.name, uint32(hr))
	}
	defer uiaRelease(pat)
	if hr := uiaCall(pat, 3); hr != 0 {
		return fmt.Errorf(T("tlačítko „%s“ nejde stisknout (0x%08x)"), b.name, uint32(hr))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Claude window

func windowRect(h uintptr) rect {
	var r rect
	procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&r)))
	return r
}

func windowExe(h uintptr) string {
	var pid uint32
	procGetWindowThreadPID.Call(h, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return ""
	}
	hp, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(hp)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(hp, 0, &buf[0], &n) != nil {
		return ""
	}
	return strings.ToLower(windows.UTF16ToString(buf[:n]))
}

// claudeWindow: the biggest visible top-level window of claude.exe (the main window, not the quick entry).
func claudeWindow() (uintptr, error) {
	var best uintptr
	var bestArea int64
	cb := syscall.NewCallback(func(h, _ uintptr) uintptr {
		if v, _, _ := procIsWindowVisible.Call(h); v == 0 {
			return 1
		}
		if l, _, _ := procGetWindowTextLen.Call(h); l == 0 {
			return 1
		}
		cls := make([]uint16, 64)
		procGetClassName.Call(h, uintptr(unsafe.Pointer(&cls[0])), uintptr(len(cls)))
		if !strings.HasPrefix(windows.UTF16ToString(cls), "Chrome_WidgetWin") {
			return 1
		}
		if !strings.HasSuffix(windowExe(h), `\claude.exe`) {
			return 1
		}
		r := windowRect(h)
		area := int64(r.R-r.L) * int64(r.B-r.T)
		if ic, _, _ := procIsIconic.Call(h); ic != 0 {
			area = 1 // minimized – still usable, but prefer a normal one
		}
		if area > bestArea {
			best, bestArea = h, area
		}
		return 1
	})
	_ = windows.EnumWindows(cb, nil)
	if best == 0 {
		return 0, errors.New(T("okno Claude nenalezeno – běží Claude Desktop?"))
	}
	return best, nil
}

// ---------------------------------------------------------------------------

func matchName(bs []uiButton, names []string, skip func(uiButton) bool) (uiButton, bool) {
	for _, cand := range names {
		for _, b := range bs {
			n := strings.ToLower(b.name + " " + b.autoID)
			if strings.Contains(n, cand) && !(skip != nil && skip(b)) {
				return b, true
			}
		}
	}
	return uiButton{}, false
}

type dictScan struct {
	all, low       []uiButton
	mic, ok, cncl  uiButton
	hasMic, listen bool
	hasOK          bool
}

func scanClaude(u *uia, hwnd uintptr) (*dictScan, error) {
	all, err := u.buttons(hwnd)
	if err != nil {
		return nil, err
	}
	s := &dictScan{all: all}
	// bottom-most first: the message box is at the bottom, so for each name the lowest button wins
	// (the window rectangle is not used – with display scaling it can be in other coordinates than UI Automation)
	s.low = append([]uiButton(nil), all...)
	sort.SliceStable(s.low, func(i, j int) bool { return s.low[i].r.cy() > s.low[j].r.cy() })
	voiceMode := func(b uiButton) bool { // the arrow next to the microphone / voice mode is something else
		n := strings.ToLower(b.name)
		return strings.Contains(n, "mode") || strings.Contains(n, "režim") || strings.Contains(n, "option") || strings.Contains(n, "možnost")
	}
	s.cncl, s.listen = matchName(s.low, dictCancelNames, nil)
	if s.listen {
		s.ok, s.hasOK = matchName(s.low, dictConfirmNames, nil)
		if !s.hasOK { // the ✓ right next to ✕
			var best uiButton
			bestDx := int32(1 << 30)
			for _, b := range s.low {
				dx := b.r.L - s.cncl.r.R
				dy := b.r.cy() - s.cncl.r.cy()
				if dx >= -4 && dx < bestDx && dy > -15 && dy < 15 && b.el != s.cncl.el {
					best, bestDx = b, dx
				}
			}
			s.ok, s.hasOK = best, best.el != 0
		}
	}
	s.mic, s.hasMic = matchName(s.low, dictMicNames, voiceMode)
	return s, nil
}

func dumpButtons(s *dictScan, hwnd uintptr) {
	wr := windowRect(hwnd)
	logf("diktování – tlačítka okna Claude (okno %d,%d–%d,%d; %d tlačítek, vypsáno nejníž položených 80):", wr.L, wr.T, wr.R, wr.B, len(s.all))
	low := s.low
	if len(low) > 80 {
		low = low[:80]
	}
	for _, b := range low {
		logf("  „%s“ id=%q [%d,%d %dx%d] enabled=%t", b.name, b.autoID, b.r.L, b.r.T, b.r.R-b.r.L, b.r.B-b.r.T, b.enabled)
	}
}

// sendEnter: fallback when no send button is found – Claude to the front, Enter.
func sendEnter(hwnd uintptr) {
	type keyInput struct {
		Type  uint32
		_     uint32
		Vk    uint16
		Scan  uint16
		Flags uint32
		Time  uint32
		Extra uintptr
		_     [8]byte
	}
	const vkMenu, vkReturn, keyUp = 0x12, 0x0D, 0x2
	in := []keyInput{{Type: 1, Vk: vkMenu}, {Type: 1, Vk: vkMenu, Flags: keyUp}} // ALT lets a background process take the foreground
	procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
	procSetForegroundWindow.Call(hwnd)
	procBringWindowToTop.Call(hwnd)
	time.Sleep(150 * time.Millisecond)
	in = []keyInput{{Type: 1, Vk: vkReturn}, {Type: 1, Vk: vkReturn, Flags: keyUp}}
	procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
}

// Dictate runs on its own OS thread (COM apartment). listening = after the action Claude listens.
func (*winSys) Dictate(action string, send bool) (bool, error) {
	type res struct {
		l   bool
		err error
	}
	ch := make(chan res, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if procSetThreadDpiCtx.Find() == nil { // real (not scaled) coordinates, same as UI Automation
			procSetThreadDpiCtx.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
		}
		procCoInitializeEx.Call(0, 0x2) // apartment threaded
		defer procCoUninitialize.Call()
		l, err := dictate(action, send)
		ch <- res{l, err}
	}()
	select {
	case r := <-ch:
		return r.l, r.err
	case <-time.After(20 * time.Second):
		return false, errors.New(T("diktování: Claude neodpovídá"))
	}
}

func dictate(action string, send bool) (bool, error) {
	hwnd, err := claudeWindow()
	if err != nil {
		return false, err
	}
	u, err := newUIA()
	if err != nil {
		return false, err
	}
	defer u.close()
	if ic, _, _ := procIsIconic.Call(hwnd); ic != 0 && action != "status" && action != "dump" {
		procShowWindow.Call(hwnd, 9) // SW_RESTORE – a minimized window has no layout
		time.Sleep(400 * time.Millisecond)
	}
	var s *dictScan
	for try := 0; try < 3; try++ { // Chromium builds its accessibility tree only after the first question
		if s != nil {
			releaseButtons(s.all)
		}
		if s, err = scanClaude(u, hwnd); err != nil {
			return false, err
		}
		if s.listen || s.hasMic || action == "dump" || action == "status" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	defer func() { releaseButtons(s.all) }()

	if action == "toggle" {
		action = "start"
		if s.listen {
			action = "confirm"
		}
	}
	switch action {
	case "status":
		return s.listen, nil
	case "dump":
		dumpButtons(s, hwnd)
		return s.listen, nil
	case "start":
		if s.listen {
			return true, nil
		}
		if !s.hasMic {
			dumpButtons(s, hwnd)
			return false, errors.New(T("tlačítko mikrofonu v Claude nenalezeno – je otevřený chat? (seznam tlačítek je v záznamu)"))
		}
		logf("diktování: start (%s)", s.mic.name)
		return true, invoke(s.mic)
	case "cancel":
		if !s.listen {
			return false, nil
		}
		logf("diktování: zrušeno (%s)", s.cncl.name)
		return false, invoke(s.cncl)
	case "confirm":
		if !s.listen {
			return false, errors.New(T("Claude teď nediktuje"))
		}
		if !s.hasOK {
			dumpButtons(s, hwnd)
			return true, errors.New(T("tlačítko potvrzení v Claude nenalezeno (seznam tlačítek je v záznamu)"))
		}
		logf("diktování: potvrzeno (%s)", s.ok.name)
		if err := invoke(s.ok); err != nil {
			return true, err
		}
		if !send {
			return false, nil
		}
		// wait for the text: the send button becomes enabled once the message box has it
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			s2, err := scanClaude(u, hwnd)
			if err != nil {
				continue
			}
			b, ok := matchName(s2.low, dictSendNames, func(b uiButton) bool { return !b.enabled })
			if ok && !s2.listen {
				logf("diktování: odesláno (%s)", b.name)
				err = invoke(b)
				releaseButtons(s2.all)
				return false, err
			}
			releaseButtons(s2.all)
		}
		logf("diktování: tlačítko Odeslat nenalezeno – posílám Enter")
		sendEnter(hwnd)
		return false, nil
	}
	return s.listen, fmt.Errorf("diktování: neznámá akce %q", action)
}

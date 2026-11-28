package main

// The agent: LeoLink.exe --agent, a scheduled task "at sign-in" of the user, without administrator rights.
// It runs in the user's session (also when it is locked) and
//   - switches on Leonzilla mode: starts the ticked programs (e.g. Dropbox, Leonzilla …), after the automatic
//     sign-in also locks the screen,
//   - executes what needs the session: lock, monitors, mute, Dropbox off / on, a message on the screen,
//   - in Leonzilla mode puts the PC to sleep (or shuts it down) when nothing has happened for a while:
//     no keyboard / mouse at the PC, no request from the phone to Leonzilla, no running Leonzilla job,
//   - ends Leonzilla mode as soon as somebody uses the keyboard or mouse at the PC (then nothing sleeps by itself).

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type agent struct {
	mu        sync.Mutex
	cfg       *Config
	cfgStamp  time.Time
	st        *AgentState
	link      *Link
	dropbox   string
	dropboxAt time.Time
	sleepIn   string
	lastPub   time.Time
	lastJSON  string
	pubMu     sync.Mutex

	dictMu      sync.Mutex // one dictation action at a time (two quick presses of the remote)
	dictating   bool       // Claude listens (known from the last action / check)
	dictPolling bool
	hotStop     func()
	hotKeys     string
}

func runAgent() {
	a := &agent{st: loadAgentState()}
	a.cfg, a.cfgStamp = loadConfig(), configStamp() // (sets the language of the log)
	logf("LeoLink %s – agent startuje (%s)", appVersion, sys.LoggedOnUser())
	a.checkBoot()
	a.connect()
	a.applyHotkeys()
	go runTray(a)
	last := time.Now().Round(0)
	for range time.Tick(5 * time.Second) {
		now := time.Now().Round(0)
		if gap := now.Sub(last); gap > 30*time.Second {
			logf("PC se probudilo (pauza %s) – znovu se připojuji", gap.Round(time.Second))
			a.link.close(false)
			a.connect()
		}
		last = now
		if st := configStamp(); !st.Equal(a.cfgStamp) {
			nc := loadConfig()
			a.mu.Lock()
			old := a.cfg
			a.cfg, a.cfgStamp = nc, st
			a.mu.Unlock()
			a.applyHotkeys()
			if nc.sameLink(old) {
				a.link.cfg = nc
				a.dropboxAt = time.Time{} // states in the new language
				a.publishSession(true)
			} else {
				a.link.close(false)
				a.connect()
			}
		}
		a.checkSleep()
		a.publishSession(false)
		writeHeartbeat(filepath.Join(userDir(), "agent_alive.json"), a.link)
	}
}

func (a *agent) connect() {
	c := a.cfg
	a.link = dial(c, "agent", map[string]handler{
		c.topic("cmd"):  a.onCmd,
		c.topic("wake"): a.onWake,
		c.topic("notify"): func(_ string, p []byte, retained bool) {
			if !retained && len(p) > 0 {
				logf("zpráva na obrazovku: %s", p)
				sys.Notify(string(p))
			}
		},
	}, func(*Link) { a.publishSession(true) })
}

// checkBoot: the service restarted the PC into Leonzilla mode (automatic sign-in) – start the programs and lock.
func (a *agent) checkBoot() {
	st := loadState()
	if st.RemoteBoot.IsZero() || st.RemoteBoot.Equal(a.st.HandledBoot) || time.Since(st.RemoteBoot) > 20*time.Minute {
		return
	}
	a.mu.Lock()
	a.st.HandledBoot = st.RemoteBoot
	a.mu.Unlock()
	if b := sys.BootTime(); !b.IsZero() && b.Add(time.Minute).Before(st.RemoteBoot) {
		// the restart did not happen – somebody signed in by hand: start the programs, but do not lock them out
		a.startLeonzilla("probuzení z Home Assistantu", false)
		return
	}
	a.startLeonzilla("po automatickém přihlášení", a.cfg.LockAfter)
}

func (a *agent) onWake(_ string, p []byte, retained bool) {
	if len(strings.TrimSpace(string(p))) == 0 || !wakeFresh(p, retained) {
		return // empty = already handled; a stale one is deleted by the service
	}
	_ = a.link.pub(a.cfg.topic("wake"), "", true)
	a.startLeonzilla("probuzení z Home Assistantu", false)
}

func (a *agent) onCmd(_ string, p []byte, _ bool) {
	cmd := strings.ToLower(strings.TrimSpace(string(p)))
	if strings.HasPrefix(cmd, "dictate") {
		go a.dictate(strings.TrimPrefix(strings.TrimPrefix(cmd, "dictate"), "_"))
		return
	}
	var err error
	switch cmd {
	case "lock":
		logf("příkaz: zamknout")
		err = sys.Lock()
	case "monitor_off":
		logf("příkaz: vypnout monitory")
		err = sys.Monitor(false)
	case "monitor_on":
		logf("příkaz: zapnout monitory")
		err = sys.Monitor(true)
		// waking the monitor moves the mouse a little – that is not somebody at the PC
		a.mu.Lock()
		if a.st.Remote {
			a.st.RemoteSince = time.Now().Add(2 * time.Second)
			_ = saveAgentState(a.st)
		}
		a.mu.Unlock()
	case "mute":
		err = sys.Mute()
	case "dropbox_off":
		logf("příkaz: Dropbox vypnout")
		err = sys.DropboxStop()
		a.dropboxAt = time.Time{}
	case "dropbox_on":
		logf("příkaz: Dropbox zapnout")
		err = sys.DropboxStart()
		a.dropboxAt = time.Time{}
	case "leonzilla":
		a.startLeonzilla("tlačítko v Home Assistantu", false)
	case "normal":
		a.endRemote("ukončeno z Home Assistantu")
	default:
		return // sleep / shutdown / restart – the service
	}
	if err != nil {
		logf("%s: %v", cmd, err)
	}
	time.AfterFunc(2*time.Second, func() { a.publishSession(true) })
}

// dictate: commands dictate / dictate_start / dictate_confirm / dictate_insert / dictate_cancel / dictate_dump from Home Assistant.
func (a *agent) dictate(action string) {
	if action == "" {
		action = "toggle"
	}
	a.mu.Lock()
	on, send := a.cfg.Dictate, a.cfg.DictateSend
	a.mu.Unlock()
	if !on && action != "dump" {
		logf("diktování: vypnuté v nastavení LeoLinku (záložka Klávesy)")
		return
	}
	if action == "insert" { // confirm, but leave the text in the message box (to add more)
		action, send = "confirm", false
	}
	a.dictMu.Lock()
	l, err := sys.Dictate(action, send)
	a.dictMu.Unlock()
	if err != nil {
		logf("diktování: %v", err)
	}
	a.setDictating(l)
	if l {
		a.pollDictation()
	}
}

// quit: "Ukončit" in the menu of the icon – the agent ends until the next sign-in (the service keeps running:
// the PC stays in Home Assistant, only the session things – icon, shortcuts, lock, monitors … – are off).
func (a *agent) quit() {
	logf("agent ukončen z ikony u hodin (do příštího přihlášení)")
	if a.hotStop != nil {
		a.hotStop()
	}
	a.link.close(true) // agent → offline in Home Assistant
	time.Sleep(300 * time.Millisecond)
	os.Exit(0)
}

// applyHotkeys: (re)registers the keyboard shortcuts (dictation, sleep key) when they changed in the settings.
func (a *agent) applyHotkeys() {
	a.mu.Lock()
	keys := a.cfg.hotkeys()
	a.mu.Unlock()
	sig := strings.Join(keys, "|")
	if sig == a.hotKeys && a.hotStop != nil {
		return
	}
	if a.hotStop != nil {
		a.hotStop()
		a.hotStop = nil
	}
	a.hotKeys = sig
	if len(nonEmpty(keys)) == 0 {
		return
	}
	stop, err := sys.Hotkeys(keys, func(i int) {
		switch i {
		case 0, 1, 2:
			a.dictate([]string{"toggle", "insert", "cancel"}[i])
		case 3:
			a.sleepKey()
		}
	})
	a.hotStop = stop
	if err != nil {
		logf("klávesové zkratky: %v", err)
	} else {
		logf("klávesové zkratky: %s", strings.Join(nonEmpty(keys), ", "))
	}
}

// sleepKey: the sleep key (e.g. the calculator key) – the PC goes to sleep.
func (a *agent) sleepKey() {
	logf("klávesa uspání – uspávám PC")
	a.mu.Lock()
	a.st.Remote = false
	_ = saveAgentState(a.st)
	a.mu.Unlock()
	_ = a.link.pub(a.cfg.topic("status"), "offline", true)
	time.Sleep(500 * time.Millisecond)
	if err := sys.Power("sleep"); err != nil {
		logf("nepovedlo se: %v", err)
		_ = a.link.pub(a.cfg.topic("status"), "online", true)
	}
}

func nonEmpty(ss []string) []string {
	out := []string{}
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (a *agent) setDictating(l bool) {
	a.mu.Lock()
	changed := a.dictating != l
	a.dictating = l
	a.mu.Unlock()
	if changed {
		a.publishSession(true)
	}
}

// pollDictation: while Claude listens, check every 3 s whether it still does (it can be stopped in Claude by hand).
func (a *agent) pollDictation() {
	a.mu.Lock()
	if a.dictPolling {
		a.mu.Unlock()
		return
	}
	a.dictPolling = true
	a.mu.Unlock()
	go func() {
		defer func() { a.mu.Lock(); a.dictPolling = false; a.mu.Unlock() }()
		for i := 0; i < 200; i++ { // max 10 min
			time.Sleep(3 * time.Second)
			a.mu.Lock()
			l := a.dictating
			a.mu.Unlock()
			if !l {
				return
			}
			a.dictMu.Lock()
			l, err := sys.Dictate("status", false)
			a.dictMu.Unlock()
			if err == nil {
				a.setDictating(l)
			}
		}
	}()
}

func (a *agent) startLeonzilla(why string, lock bool) {
	logf("režim Leonzilla zapnut (%s)", T(why))
	a.mu.Lock()
	apps := append([]App(nil), a.cfg.Apps...)
	a.mu.Unlock()
	for _, app := range apps {
		if !app.On || strings.TrimSpace(app.Path) == "" {
			continue
		}
		exe := filepath.Base(strings.ReplaceAll(app.Path, `\`, "/"))
		if strings.HasPrefix(strings.ToLower(app.Path), "shell:") && app.Name != "" {
			exe = app.Name + ".exe" // shell:AppsFolder\Claude_…!Claude → claude.exe
		}
		if strings.EqualFold(filepath.Ext(exe), ".exe") && sys.ProcRunning(exe) {
			logf("  %s už běží", app.Name)
			continue
		}
		if err := sys.StartApp(app); err != nil {
			logf("  %s se nepodařilo spustit: %v", app.Name, err)
		} else {
			logf("  spuštěno: %s", app.Name)
		}
	}
	a.mu.Lock()
	a.st.Remote, a.st.RemoteSince = true, time.Now()
	_ = saveAgentState(a.st)
	a.mu.Unlock()
	if lock {
		time.Sleep(3 * time.Second)
		if err := sys.Lock(); err != nil {
			logf("zamknutí: %v", err)
		} else {
			logf("obrazovka zamčena")
		}
	}
	a.publishSession(true)
}

func (a *agent) endRemote(why string) {
	a.mu.Lock()
	was := a.st.Remote
	a.st.Remote = false
	_ = saveAgentState(a.st)
	a.mu.Unlock()
	if was {
		logf("režim Leonzilla ukončen (%s)", T(why))
	}
	a.publishSession(true)
}

// ---------------------------------------------------------------------------
// Leonzilla tells what it is doing in %LOCALAPPDATA%\Leonzilla\activity.json (since 1.11.20):
// busy = a job is running, lastRemote = the last request from the phone.

type lzActivity struct {
	Busy       bool      `json:"busy"`
	LastRemote time.Time `json:"lastRemote"`
	Updated    time.Time `json:"updated"`
}

func leonzillaActivity() lzActivity {
	var act lzActivity
	local := os.Getenv("LOCALAPPDATA")
	if b, err := os.ReadFile(filepath.Join(local, "Leonzilla", "activity.json")); err == nil {
		_ = json.Unmarshal(b, &act)
	}
	if act.Busy && time.Since(act.Updated) > 15*time.Minute {
		act.Busy = false // Leonzilla ended without writing the file again
	}
	return act
}

// checkSleep: Leonzilla mode – nobody at the PC and nothing from the phone for SleepMin minutes → sleep / shut down.
func (a *agent) checkSleep() {
	a.mu.Lock()
	remote, since := a.st.Remote, a.st.RemoteSince
	cfg := a.cfg
	a.mu.Unlock()
	if !remote {
		a.setSleepIn("—")
		return
	}
	lastInput := time.Now().Add(-time.Duration(sys.IdleSeconds()) * time.Second)
	if lastInput.After(since.Add(10 * time.Second)) {
		a.endRemote("u PC někdo je – klávesnice nebo myš")
		return
	}
	if !cfg.AutoSleep {
		a.setSleepIn(T("vypnuto"))
		return
	}
	act := leonzillaActivity()
	if act.Busy {
		a.setSleepIn(T("čeká – Leonzilla pracuje"))
		return
	}
	last := since
	if act.LastRemote.After(last) {
		last = act.LastRemote
	}
	left := time.Duration(cfg.SleepMin)*time.Minute - time.Since(last)
	if left > 0 {
		a.setSleepIn(fmt.Sprintf(T("za %d min"), int(math.Ceil(left.Minutes()))))
		return
	}
	if cfg.SleepAct == "shutdown" {
		logf("režim Leonzilla: %d min se nic neděje – vypínám PC", cfg.SleepMin)
	} else {
		logf("režim Leonzilla: %d min se nic neděje – uspávám PC", cfg.SleepMin)
	}
	a.mu.Lock()
	a.st.Remote = false
	_ = saveAgentState(a.st)
	a.mu.Unlock()
	a.setSleepIn("—")
	a.publishSession(true)
	_ = a.link.pub(cfg.topic("status"), "offline", true)
	time.Sleep(500 * time.Millisecond)
	if err := sys.Power(cfg.SleepAct); err != nil {
		logf("nepovedlo se: %v", err)
		_ = a.link.pub(cfg.topic("status"), "online", true)
	}
}

// trayStatus: lines for the tooltip / menu of the icon next to the clock.
func (a *agent) trayStatus() string {
	a.mu.Lock()
	remote, sleepIn, link := a.st.Remote, a.sleepIn, a.link
	a.mu.Unlock()
	mq := T("MQTT: nepřipojeno")
	if link != nil && link.Up() {
		mq = T("MQTT: připojeno")
	}
	lz := T("Režim Leonzilla: ne")
	if remote {
		lz = T("Režim Leonzilla: zapnutý")
		if sleepIn != "" && sleepIn != "—" {
			lz += " – " + T("uspání") + " " + sleepIn
		}
	}
	return "LeoLink " + appVersion + "\n" + mq + "\n" + lz
}

func (a *agent) setSleepIn(s string) { a.mu.Lock(); a.sleepIn = s; a.mu.Unlock() }

func (a *agent) publishSession(force bool) {
	a.pubMu.Lock()
	defer a.pubMu.Unlock()
	if a.dropboxAt.IsZero() || time.Since(a.dropboxAt) > 2*time.Minute {
		a.dropbox, a.dropboxAt = sys.DropboxState(), time.Now() // reading the pause state takes a moment – not every 5 s
	}
	lz := T("neběží")
	if sys.ProcRunning("Leonzilla.exe") {
		lz = T("běží")
		if leonzillaActivity().Busy {
			lz = T("pracuje")
		}
	}
	a.mu.Lock()
	m := map[string]any{"remote": a.st.Remote, "leonzilla": lz, "dropbox": T(a.dropbox),
		"idle": sys.IdleSeconds() / 60, "sleepIn": a.sleepIn, "dictating": a.dictating}
	if a.sleepIn == "" {
		m["sleepIn"] = "—"
	}
	a.mu.Unlock()
	b, _ := json.Marshal(m)
	if !force && string(b) == a.lastJSON && time.Since(a.lastPub) < time.Minute {
		return
	}
	if a.link.pub(a.cfg.topic("session"), b, true) == nil {
		a.lastJSON, a.lastPub = string(b), time.Now()
	}
}

// runSleep: LeoLink.exe --sleep – the PC goes to sleep at once (replaces a one-purpose sleep program started by
// the keyboard software). Home Assistant gets "offline" first (max 2 s, so a missing broker does not delay it).
func runSleep() {
	c := loadConfig()
	logf("uspávám PC (LeoLink.exe --sleep)")
	if c.Broker != "" {
		done := make(chan struct{})
		go func() { _ = publishOnce(c, c.topic("status"), "offline", true); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	if err := sys.Power("sleep"); err != nil {
		logf("nepovedlo se: %v", err)
	}
}

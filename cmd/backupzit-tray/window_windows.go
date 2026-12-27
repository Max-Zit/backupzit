package main

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

//go:embed ui.html
var uiHTML string

//go:embed icons/app.ico
var appIcon []byte

// statusWindow is the "Open BackupZit Agent" window. It is rendered with
// WebView2, which is part of Windows 11 and current Windows 10, but not of older
// systems and many servers; without it the console opens in the browser instead.
type statusWindow struct {
	mu      sync.Mutex
	w       webview2.WebView
	hwnd    uintptr
	opening bool
}

func newStatusWindow() *statusWindow { return &statusWindow{} }

func (s *statusWindow) isOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w != nil
}

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	procSetForeground = user32.NewProc("SetForegroundWindow")
	procShowWindow    = user32.NewProc("ShowWindow")
	procSendMessage   = user32.NewProc("SendMessageW")
	procLoadImage     = user32.NewProc("LoadImageW")
	procPostMessage   = user32.NewProc("PostMessageW")
	procIsIconic      = user32.NewProc("IsIconic")
	procEnumThread    = user32.NewProc("EnumThreadWindows")
	procDestroyWindow = user32.NewProc("DestroyWindow")
)

func (s *statusWindow) show(t *tray) {
	s.mu.Lock()
	if s.w != nil {
		h := s.hwnd
		s.mu.Unlock()
		if r, _, _ := procIsIconic.Call(h); r != 0 {
			_, _, _ = procShowWindow.Call(h, 9) // SW_RESTORE
		}
		_, _, _ = procSetForeground.Call(h)
		return
	}
	busy := s.opening
	s.opening = true
	s.mu.Unlock()
	if busy {
		return
	}
	// Not here: this is the thread of the tray icon, and WebView2 can take its
	// time.
	go func() {
		ready := make(chan bool, 1)
		go s.run(t, ready)
		ok := <-ready
		s.mu.Lock()
		s.opening = false
		s.mu.Unlock()
		if !ok {
			t.withoutWindow()
		}
	}()
}

// webViewLog receives what the WebView2 library writes to the standard log:
// only the reason why it is about to end the whole program, when WebView2
// reports an error while it starts. The console opens before that.
type webViewLog struct{ t *tray }

// Everything else is dropped before the tray's lock is asked for: the library of
// the icon logs while the lock is held.
func (l webViewLog) Write(b []byte) (int, error) {
	if s := string(b); !strings.Contains(s, "Creating environment failed") && !strings.Contains(s, "Creating controller failed") {
		return len(b), nil
	}
	if consoleAddress(l.t.summary().Status) != "" {
		l.t.openConsole()
	}
	return len(b), nil
}

func (s *statusWindow) run(t *tray, ready chan<- bool) {
	// Never unlocked: the thread ends with this function, and with it whatever is
	// left in its message queue (a quit message would end the next window).
	runtime.LockOSThread()
	// The library shows its window first and starts WebView2 then. When that
	// fails, or never answers, the empty window stayed on the screen with
	// nobody to serve it: Windows showed it as hanging (#208).
	thread := windows.GetCurrentThreadId()
	started, up := make(chan struct{}), false
	defer func() {
		if up {
			return
		}
		close(started)
		// Closed while it waited, the library goes on without a browser and fails.
		_ = recover()
		destroyWindows(thread)
		ready <- false
	}()
	go func() {
		select {
		case <-started:
		case <-time.After(webViewWait):
			closeWindows(thread)
		}
	}()
	dataDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "BackupZit", "TrayWebView")
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:  dataDir,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title: "BackupZit Agent", Width: 860, Height: 620, Center: true,
		},
	})
	if w == nil {
		return
	}
	up = true
	close(started)
	hwnd := uintptr(w.Window())
	setWindowIcon(hwnd)
	w.SetSize(720, 480, webview2.HintMin)
	_ = w.Bind("bzStatus", func() Summary { return t.summary() })
	_ = w.Bind("bzRun", func(id float64) string { return t.runJob(int64(id)) })
	_ = w.Bind("bzConsole", func() { t.openConsole() })
	_ = w.Bind("bzVersion", func() string { return version })
	w.SetHtml(uiHTML)
	s.mu.Lock()
	s.w, s.hwnd = w, hwnd
	s.mu.Unlock()
	ready <- true
	w.Run()
	s.mu.Lock()
	s.w, s.hwnd = nil, 0
	s.mu.Unlock()
	w.Destroy()
}

// update pushes a new summary to the open window.
func (s *statusWindow) update(sum Summary) {
	s.mu.Lock()
	w := s.w
	s.mu.Unlock()
	if w == nil {
		return
	}
	b, _ := json.Marshal(sum)
	w.Dispatch(func() { w.Eval("window.bzUpdate && window.bzUpdate(" + string(b) + ")") })
}

func (s *statusWindow) close() {
	s.mu.Lock()
	h := s.hwnd
	s.mu.Unlock()
	if h != 0 {
		_, _, _ = procPostMessage.Call(h, 0x0010, 0, 0) // WM_CLOSE
	}
}

// setWindowIcon loads the BackupZit icon for the window title bar and the
// taskbar.
func setWindowIcon(hwnd uintptr) {
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "BackupZit")
	_ = os.MkdirAll(dir, 0o700) // #nosec G703 -- icon file in the user's own profile
	p := filepath.Join(dir, "backupzit.ico")
	if err := os.WriteFile(p, appIcon, 0o600); err != nil { // #nosec G703 -- icon file in the user's own profile
		return
	}
	path, _ := windows.UTF16PtrFromString(p)
	const imageIcon, lrLoadFromFile, wmSetIcon = 1, 0x10, 0x0080
	for i, size := range []uintptr{16, 32} {
		h, _, _ := procLoadImage.Call(0, uintptr(unsafe.Pointer(path)), imageIcon, size, size, lrLoadFromFile) // #nosec G103 -- pointer passed to a Windows API call
		if h != 0 {
			_, _, _ = procSendMessage.Call(hwnd, wmSetIcon, uintptr(i), h) // ICON_SMALL for 16, ICON_BIG for 32
		}
	}
}

// withoutWindow opens the console in the browser, or tells the state in a message
// when there is no console to open: a click must never do nothing.
func (t *tray) withoutWindow() {
	s := t.summary()
	if s.Status == nil { // just started
		s = t.refresh()
	}
	if consoleAddress(s.Status) != "" {
		t.openConsole()
		return
	}
	text := s.Headline + "\n\nThis computer has no WebView2 runtime, which the status window needs."
	_, _ = windows.MessageBox(0, windows.StringToUTF16Ptr(text), windows.StringToUTF16Ptr("BackupZit Agent"), windows.MB_OK|windows.MB_ICONINFORMATION|windows.MB_SETFOREGROUND)
}

// webViewWait is how long WebView2 may take to start; it needs a second or
// two, the first time on a busy computer more.
const webViewWait = 45 * time.Second

// eachWindow calls f for the top-level windows of a thread.
func eachWindow(thread uint32, f func(hwnd uintptr)) {
	var found []uintptr
	cb := windows.NewCallback(func(hwnd, _ uintptr) uintptr {
		found = append(found, hwnd)
		return 1
	})
	_, _, _ = procEnumThread.Call(uintptr(thread), cb, 0)
	for _, h := range found {
		f(h)
	}
}

// closeWindows asks the windows of another thread to close, which ends the wait
// for WebView2 there.
func closeWindows(thread uint32) {
	eachWindow(thread, func(h uintptr) { _, _, _ = procPostMessage.Call(h, 0x0010, 0, 0) }) // WM_CLOSE
}

// destroyWindows removes the windows of the calling thread.
func destroyWindows(thread uint32) {
	eachWindow(thread, func(h uintptr) { _, _, _ = procDestroyWindow.Call(h) })
}

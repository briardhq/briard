package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"briard.io/agent/cloud"
	"briard.io/agent/reportcard"
	"briard.io/shared/api"
)

// The window is Windows' own task dialog, the one an installer of Windows' shows: Briard's icon,
// a bold line, the step under it and a moving bar while the install runs, then the same window
// turned to how it ended. The install runs beside it and sends it each line; the dialog runs its
// own message loop on this thread until it is closed.
//
// The task dialog is Common Controls 6, which a program gets only by asking for it in its
// manifest -- briard-setup.manifest, compiled into the program by the release build
// (briard-setup.rc). A build without it opens no window: it says so in a message box and
// installs nothing.
//
// The install cannot be stopped halfway (install.ps1 has no point to stop at that leaves nothing
// behind), so while it runs the window's one button is disabled and closing it is refused.

var (
	user32                 = windows.NewLazySystemDLL("user32.dll")
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procTaskDialogIndirect = windows.NewLazySystemDLL("comctl32.dll").NewProc("TaskDialogIndirect")
	procSendMessageW       = user32.NewProc("SendMessageW")
	procOpenClipboard      = user32.NewProc("OpenClipboard")
	procCloseClipboard     = user32.NewProc("CloseClipboard")
	procEmptyClipboard     = user32.NewProc("EmptyClipboard")
	procSetClipboardData   = user32.NewProc("SetClipboardData")
	procGlobalAlloc        = kernel32.NewProc("GlobalAlloc")
	procGlobalFree         = kernel32.NewProc("GlobalFree")
	procGlobalLock         = kernel32.NewProc("GlobalLock")
	procGlobalUnlock       = kernel32.NewProc("GlobalUnlock")
	procRtlMoveMemory      = kernel32.NewProc("RtlMoveMemory")
)

// The clipboard's words: a movable block of UTF-16 text.
const (
	gmemMoveable  = 0x0002
	cfUnicodeText = 13
)

const (
	tdfEnableHyperlinks       = 0x0001
	tdfShowMarqueeProgressBar = 0x0400
	tdcbfCancelButton         = 0x0008
	tdcbfCloseButton          = 0x0020

	tdnCreated          = 0
	tdnButtonClicked    = 2
	tdnHyperlinkClicked = 3

	wmUser                   = 0x0400
	tdmNavigatePage          = wmUser + 101
	tdmSetProgressBarMarquee = wmUser + 107
	tdmSetElementText        = wmUser + 108
	tdmEnableButton          = wmUser + 111
	tdmSetButtonShield       = wmUser + 115
	tdeContent               = 0

	tdErrorIcon = 0xFFFE // MAKEINTRESOURCE(-2)
	iconID      = 1      // the icon, ../briard.rc
	idCancel    = 2
	idClose     = 8
	idRestart   = 100
	idLater     = 101
	idSend      = 102
	idCopy      = 103
	idInstall   = 104

	// The width the window keeps from page to page, in dialog units, so a step's text changes
	// its height at most and never its width.
	dialogWidth = 280
)

// dialog is the one setup window: its handle once it exists, and what each page's layout points
// into, kept reachable until the window is gone.
type dialog struct {
	hwnd    uintptr
	created chan struct{}
	once    sync.Once
	done    atomic.Bool // the install has ended: the window may close
	first   bool        // the page before the install: nothing runs, and the window closes on either button
	sending atomic.Bool // a report is on its way: the window stays for what becomes of it
	inst    uintptr
	keep    []any

	// The failure on the page, set before the page is shown.
	why        string
	report     api.Report
	reportPath string
}

// The one window, and notified as Windows calls it; both set before it opens.
var (
	theDialog *dialog
	callback  uintptr
)

// openDialog makes the window and returns the button it was closed with.
func (d *dialog) openDialog(p page) (pressed int32, err error) {
	if err := procTaskDialogIndirect.Find(); err != nil {
		return 0, fmt.Errorf("%w.\n\nThis build of it lacks its manifest; the published one has it", err)
	}
	runtime.LockOSThread() // the dialog's thread is the one that made it
	var h windows.Handle
	windows.GetModuleHandleEx(0, nil, &h)
	d.inst = uintptr(h)
	if callback == 0 {
		callback = syscall.NewCallback(notified)
	}
	theDialog = d
	cfg := d.layout(p)
	if hr, _, _ := procTaskDialogIndirect.Call(uintptr(unsafe.Pointer(&cfg[0])), uintptr(unsafe.Pointer(&pressed)), 0, 0); hr != 0 {
		return 0, fmt.Errorf("error 0x%08X", hr)
	}
	return pressed, nil
}

// noWindow says that the window did not open, and that nothing was done without it.
func noWindow(err error) int {
	tell(fmt.Sprintf("Briard Setup could not open its window, so it installed nothing: %v.", err))
	return 1
}

// askFirst shows the first page; true is Install. Nothing runs under it and nothing is asked of
// Windows yet: the shield on the button says that Windows asks next.
func askFirst() (bool, error) {
	d := &dialog{created: make(chan struct{}), first: true}
	d.done.Store(true)
	pressed, err := d.openDialog(welcome)
	return pressed == idInstall, err
}

// installWindow runs the install in the window, writing its output to log as well, and returns its
// exit code; on Restart now it restarts Windows, as install.ps1's own ending does.
func installWindow(log io.Writer, logPath string) int {
	d := &dialog{created: make(chan struct{})}
	code := 1
	go func() {
		<-d.created
		lines := &lineWriter{d: d}
		code = runInstall(io.MultiWriter(log, lines))
		lines.flush()
		d.done.Store(true)
		if code != 0 && code != 3010 && d.writeReport(stopped(code, lines.tail), lines.stage, logPath) {
			d.navigate(failure(d.why, "", glance(d.report.Text)))
			return
		}
		d.navigate(ending(code, lines.tail, logPath))
	}()
	pressed, err := d.openDialog(installing)
	if err != nil {
		return noWindow(err)
	}
	if code == 3010 && pressed == idRestart {
		restart()
	}
	return code
}

// writeReport makes the failed install's report and its file, beside the log. False when there is no
// file to show, and then none is offered: nobody is asked to send what they cannot read.
func (d *dialog) writeReport(why, stage, logPath string) bool {
	output, err := os.ReadFile(logPath)
	if err != nil {
		return false
	}
	d.why, d.report = why, newReport(why, stage, string(output), reportcard.NewRedactor())
	d.reportPath = filepath.Join(filepath.Dir(logPath), "briard-report.txt")
	return os.WriteFile(d.reportPath, []byte(d.report.Text), 0o600) == nil
}

// send is the page's Send, pressed by the person: the report's file as it stands now goes, and the
// page turns to its reference, or says that it did not arrive.
func (d *dialog) send() {
	if !d.sending.CompareAndSwap(false, true) {
		return
	}
	for _, id := range []uintptr{idSend, idCopy, idClose} {
		sendMessage(d.hwnd, tdmEnableButton, id, 0)
	}
	go func() {
		defer d.sending.Store(false)
		r := d.report
		text, err := readReport(d.reportPath)
		if err == nil {
			r.Text = text
			var ref string
			if ref, err = cloud.SendReport(context.Background(), reportURL(), r); err == nil {
				d.navigate(sent(d.why, ref))
				return
			}
		}
		d.navigate(failure(d.why, notSent(err), glance(d.report.Text)))
	}()
}

// copyReport is the page's Copy.
func (d *dialog) copyReport() {
	text, err := readReport(d.reportPath)
	if err == nil {
		err = setClipboard(d.hwnd, text)
	}
	note := "The report is copied."
	if err != nil {
		note = "It was not copied: " + period(plain(err.Error()))
	}
	d.navigate(failure(d.why, note, glance(d.report.Text)))
}

// open follows a link on a page. A page on the web goes through Explorer, which opens it as the person
// and not as the administrator this program runs as.
func (d *dialog) open(link string) {
	root := os.Getenv("SystemRoot")
	switch link {
	case linkReport:
		_ = exec.Command(filepath.Join(root, `System32\notepad.exe`), d.reportPath).Start()
	case linkHelp:
		_ = exec.Command(filepath.Join(root, "explorer.exe"), helpLink).Start()
	case linkLicense:
		_ = exec.Command(filepath.Join(root, "explorer.exe"), licenseURL).Start()
	case linkDriver:
		_ = exec.Command(filepath.Join(root, "explorer.exe"), driverURL).Start()
	}
}

// setClipboard puts text on the clipboard.
func setClipboard(hwnd uintptr, text string) error {
	t, err := windows.UTF16FromString(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n"))
	if err != nil {
		return err
	}
	if r, _, err := procOpenClipboard.Call(hwnd); r == 0 {
		return err
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	h, _, err := procGlobalAlloc.Call(gmemMoveable, uintptr(len(t)*2))
	if h == 0 {
		return err
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return err
	}
	procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)*2))
	procGlobalUnlock.Call(h)
	if r, _, err := procSetClipboardData.Call(cfUnicodeText, h); r == 0 { // it is the system's from here on
		procGlobalFree.Call(h)
		return err
	}
	return nil
}

// notified answers the dialog: start the bar and disable the button when the window opens, and keep
// it open until the install has ended, and over a press of Send or Copy.
func notified(hwnd, msg, wparam, lparam, data uintptr) uintptr {
	d := theDialog
	switch msg {
	case tdnCreated:
		d.hwnd = hwnd
		if d.first {
			sendMessage(hwnd, tdmSetButtonShield, idInstall, 1)
			return 0
		}
		sendMessage(hwnd, tdmSetProgressBarMarquee, 1, 30)
		sendMessage(hwnd, tdmEnableButton, idCancel, 0)
		d.once.Do(func() { close(d.created) })
	case tdnButtonClicked:
		switch {
		case !d.done.Load() || d.sending.Load():
			return 1 // S_FALSE: the window stays
		case wparam == idSend:
			d.send()
			return 1
		case wparam == idCopy:
			d.copyReport()
			return 1
		}
	case tdnHyperlinkClicked:
		d.open(windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&lparam))))
	}
	return 0
}

// step shows the stage the install is on under the bold line.
func (d *dialog) step(s string) {
	t, _ := windows.UTF16FromString(s)
	sendMessage(d.hwnd, tdmSetElementText, tdeContent, uintptr(unsafe.Pointer(&t[0])))
	runtime.KeepAlive(t)
}

// navigate turns the window to p.
func (d *dialog) navigate(p page) {
	cfg := d.layout(p)
	sendMessage(d.hwnd, tdmNavigatePage, 0, uintptr(unsafe.Pointer(&cfg[0])))
	runtime.KeepAlive(cfg)
}

// layout is p as a TASKDIALOGCONFIG: commctrl.h declares it packed to one byte, which no Go
// struct can be, so it is written field by field, in its order, into a byte slice.
func (d *dialog) layout(p page) []byte {
	var b bytes.Buffer
	u32 := func(v uint32) { binary.Write(&b, binary.LittleEndian, v) }
	ptr := func(v uintptr) { binary.Write(&b, binary.LittleEndian, uint64(v)) }
	str := func(s string) uintptr {
		if s == "" {
			return 0
		}
		t, _ := windows.UTF16FromString(s)
		d.keep = append(d.keep, t)
		return uintptr(unsafe.Pointer(&t[0]))
	}
	flags, common, icon, first := uint32(0), uint32(tdcbfCloseButton), uintptr(iconID), uint32(idRestart)
	type button struct {
		id   int32
		text string
	}
	var own []button
	switch {
	case p.running:
		flags, common = tdfShowMarqueeProgressBar, tdcbfCancelButton
	case p.first:
		common, own, first = tdcbfCancelButton, []button{{idInstall, "Install"}}, idInstall
	case p.restart:
		common, own = 0, []button{{idRestart, "Restart now"}, {idLater, "Later"}}
	case p.report:
		// Close is the button Enter presses: a report goes because Send was chosen.
		own, first = []button{{idSend, "Send"}, {idCopy, "Copy"}}, idClose
	}
	if p.links {
		flags |= tdfEnableHyperlinks
	}
	var buttons []byte
	for _, bt := range own {
		var e bytes.Buffer
		binary.Write(&e, binary.LittleEndian, bt.id)
		binary.Write(&e, binary.LittleEndian, uint64(str(bt.text)))
		buttons = append(buttons, e.Bytes()...)
	}
	d.keep = append(d.keep, buttons)
	if p.failed {
		icon = tdErrorIcon
	}
	u32(160)                       // cbSize
	ptr(0)                         // hwndParent
	ptr(d.inst)                    // hInstance
	u32(flags)                     // dwFlags
	u32(common)                    // dwCommonButtons
	ptr(str("Briard Setup"))       // pszWindowTitle
	ptr(icon)                      // pszMainIcon: a resource of hInstance, by its id
	ptr(str(p.instruction))        // pszMainInstruction
	ptr(str(p.content))            // pszContent
	u32(uint32(len(buttons) / 12)) // cButtons
	if len(buttons) > 0 {
		ptr(uintptr(unsafe.Pointer(&buttons[0]))) // pButtons
	} else {
		ptr(0)
	}
	u32(first)            // nDefaultButton (a page without it takes its first)
	u32(0)                // cRadioButtons
	ptr(0)                // pRadioButtons
	u32(0)                // nDefaultRadioButton
	ptr(0)                // pszVerificationText
	ptr(str(p.details))   // pszExpandedInformation
	ptr(str(detailsHide)) // pszExpandedControlText
	ptr(str(detailsShow)) // pszCollapsedControlText
	ptr(0)                // pszFooterIcon
	ptr(0)                // pszFooter
	ptr(callback)         // pfCallback
	ptr(0)                // lpCallbackData
	u32(dialogWidth)      // cxWidth
	cfg := b.Bytes()
	d.keep = append(d.keep, cfg)
	return cfg
}

const (
	detailsShow = "Show details"
	detailsHide = "Hide details"
)

func sendMessage(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	r, _, _ := procSendMessageW.Call(hwnd, uintptr(msg), wparam, lparam)
	return r
}

// lineWriter hands the window the install's output a line at a time, and keeps its last lines
// for the page a failure ends on.
type lineWriter struct {
	d     *dialog
	part  []byte
	tail  []string
	stage string // the last one shown
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.part = append(w.part, b...)
	for {
		i := bytes.IndexByte(w.part, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.line(string(w.part[:i]))
		w.part = w.part[i+1:]
	}
}

func (w *lineWriter) flush() {
	if len(w.part) > 0 {
		w.line(string(w.part))
		w.part = nil
	}
}

func (w *lineWriter) line(l string) {
	l = strings.TrimRight(l, "\r ")
	if strings.TrimSpace(l) == "" {
		return
	}
	if s := step(l); s != "" {
		w.stage = s
		w.d.step(s)
	}
	if w.tail = append(w.tail, l); len(w.tail) > detailLines {
		w.tail = w.tail[1:]
	}
}

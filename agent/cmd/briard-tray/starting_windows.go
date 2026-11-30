package main

import (
	"bytes"
	"encoding/binary"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"briard.io/agent/host"
)

// The window a launch shows while Briard starts: Windows' task dialog -- Briard's icon, a bold
// line and a moving bar, the window briard-setup shows while it installs -- on a thread of its
// own, since the dialog runs its own message loop until it closes. It closes when the page opens
// or the launch fails (endStarting), or when the person closes it, which ends nothing: the page
// still opens when Briard is ready.
//
// A window, not a notification: a toast shows for seconds, is never held, and Do Not Disturb hides
// it, while a first start's wait is a minute or more of a desktop that otherwise says nothing.

var (
	taskDialogIndirect = windows.NewLazySystemDLL("comctl32.dll").NewProc("TaskDialogIndirect")
	sendMessage        = user32.NewProc("SendMessageW")
)

const (
	tdfShowMarqueeProgressBar = 0x0400
	tdcbfCloseButton          = 0x0020
	tdnCreated                = 0
	tdmClickButton            = 0x0400 + 102 // WM_USER + 102
	tdmSetProgressBarMarquee  = 0x0400 + 107
	idClose                   = 8
	iconID                    = 1 // the program's icon, ../briard.rc

	startingNote = "Briard is starting and opens when it is ready."
)

// starting is the one window: its handle once it exists, and whether it is still wanted -- a
// launch that ends before the window has come up closes it as it does.
var starting struct {
	mu   sync.Mutex
	wnd  uintptr
	want bool
}

// showStarting opens the window, unless it is open. Without Common Controls 6 (the manifest, which
// every published build carries) there is no task dialog, and the note says it instead.
//
// first is the install's hand-over, and the window says it is the first launch: the wait is the
// first start's, a minute or more, and a household told so does not expect the window at every
// logon. A Start menu click that meets Briard starting says only that.
func (t *tray) showStarting(first bool) {
	if taskDialogIndirect.Find() != nil {
		t.say(startingNote)
		return
	}
	starting.mu.Lock()
	defer starting.mu.Unlock()
	if starting.want {
		return
	}
	starting.want = true
	go func() {
		runtime.LockOSThread() // the dialog's thread is the one that made it
		var keep []any
		cfg := startingLayout(&keep, first)
		taskDialogIndirect.Call(uintptr(unsafe.Pointer(&cfg[0])), 0, 0, 0)
		runtime.KeepAlive(keep)
		starting.mu.Lock()
		starting.wnd, starting.want = 0, false
		starting.mu.Unlock()
	}()
}

// endStarting closes the window, now or as soon as it exists.
func endStarting() {
	starting.mu.Lock()
	defer starting.mu.Unlock()
	starting.want = false
	if starting.wnd != 0 {
		postMessage.Call(starting.wnd, tdmClickButton, idClose, 0)
	}
}

var startingCallback = syscall.NewCallback(func(wnd, m, wp, lp, data uintptr) uintptr {
	if m == tdnCreated {
		sendMessage.Call(wnd, tdmSetProgressBarMarquee, 1, 30)
		starting.mu.Lock()
		starting.wnd = wnd
		ended := !starting.want
		starting.mu.Unlock()
		if ended {
			postMessage.Call(wnd, tdmClickButton, idClose, 0)
		}
	}
	return 0
})

// startingLayout is the window as a TASKDIALOGCONFIG: commctrl.h declares it packed to one byte,
// which no Go struct can be, so it is written field by field, in its order, into a byte slice
// (briard-setup's window is the same). keep holds what it points into.
func startingLayout(keep *[]any, first bool) []byte {
	var b bytes.Buffer
	u32 := func(v uint32) { binary.Write(&b, binary.LittleEndian, v) }
	ptr := func(v uintptr) { binary.Write(&b, binary.LittleEndian, uint64(v)) }
	str := func(s string) uintptr {
		p, _ := windows.UTF16FromString(s)
		*keep = append(*keep, p)
		return uintptr(unsafe.Pointer(&p[0]))
	}
	instruction := "Briard is starting"
	if first {
		instruction = "Preparing Briard for its first launch"
	}
	var inst windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &inst)
	u32(160)                                               // cbSize
	ptr(0)                                                 // hwndParent
	ptr(uintptr(inst))                                     // hInstance
	u32(tdfShowMarqueeProgressBar)                         // dwFlags
	u32(tdcbfCloseButton)                                  // dwCommonButtons
	ptr(str("Briard"))                                     // pszWindowTitle
	ptr(iconID)                                            // pszMainIcon: a resource of hInstance, by its id
	ptr(str(instruction))                                  // pszMainInstruction
	ptr(str("It opens in your browser when it is ready.")) // pszContent
	u32(0)                                                 // cButtons
	ptr(0)                                                 // pButtons
	u32(0)                                                 // nDefaultButton
	u32(0)                                                 // cRadioButtons
	ptr(0)                                                 // pRadioButtons
	u32(0)                                                 // nDefaultRadioButton
	ptr(0)                                                 // pszVerificationText
	ptr(0)                                                 // pszExpandedInformation
	ptr(0)                                                 // pszExpandedControlText
	ptr(0)                                                 // pszCollapsedControlText
	ptr(0)                                                 // pszFooterIcon
	ptr(0)                                                 // pszFooter
	ptr(startingCallback)                                  // pfCallback
	ptr(0)                                                 // lpCallbackData
	u32(0)                                                 // cxWidth: the dialog's own
	cfg := b.Bytes()
	*keep = append(*keep, cfg)
	return cfg
}

// endOpenTask deletes the install's hand-over task (host.OpenTask), so it runs once, as Windows
// deletes a RunOnce value before running it. schtasks is a console program: without
// CREATE_NO_WINDOW it would open a console window over the person's desktop.
func endOpenTask() {
	c := exec.Command("schtasks", "/delete", "/tn", host.OpenTask, "/f")
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	_ = c.Run()
}

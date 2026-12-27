package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// After WM_ENDSESSION the engine is closed for good and instance.json is gone: the process must
// exit, or it would stay alive, stopped and unreachable, when the shutdown does not happen.
func TestEndSessionCleansUpAndExits(t *testing.T) {
	var codes []int
	prev := exitProcess
	exitProcess = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { exitProcess = prev })

	e := newIdleEngine(t)
	dir := t.TempDir()
	s := &shutdown{eng: e, instance: filepath.Join(dir, "instance.json"), profile: filepath.Join(dir, "wv2-x")}
	writeFile(t, s.instance, "{}")
	writeFile(t, filepath.Join(s.profile, "f"), "x")

	s.endSession()
	if !e.Closed() {
		t.Error("engine still open")
	}
	for _, p := range []string{s.instance, s.profile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind", filepath.Base(p))
		}
	}
	if len(codes) != 1 || codes[0] != 0 {
		t.Fatalf("exit calls %v, want [0]", codes)
	}

	// A second WM_ENDSESSION (or main's own cleanup) after it is harmless.
	s.endSession()
	if len(codes) != 2 {
		t.Errorf("exit calls %v", codes)
	}
}

func TestEndSessionExitsAfterPanic(t *testing.T) {
	var codes []int
	prev := exitProcess
	exitProcess = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { exitProcess = prev })

	// An engine without a store panics while saving the library.
	s := &shutdown{eng: &Engine{}}
	s.endSession()
	if len(codes) != 1 {
		t.Fatalf("exit calls %v after a panic", codes)
	}
}

func TestCleanupWebViewProfilesWithGlobSyntax(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Locksalot [v2]")
	writeFile(t, filepath.Join(dir, "wv2-old", "Cookies"), "x")
	writeFile(t, filepath.Join(dir, "settings.json"), "{}")
	cleanupWebViewProfiles(dir)
	if _, err := os.Stat(filepath.Join(dir, "wv2-old")); !os.IsNotExist(err) {
		t.Error("old profile left behind")
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); err != nil {
		t.Errorf("settings removed: %v", err)
	}
}

func TestClearWebViewEnv(t *testing.T) {
	t.Setenv("WEBVIEW2_USER_DATA_FOLDER", `C:\elsewhere`)
	clearWebViewEnv()
	if v, ok := os.LookupEnv("WEBVIEW2_USER_DATA_FOLDER"); ok {
		t.Errorf("still set to %q", v)
	}
}

// An instance running as administrator owns a mutex this one cannot open: it is still running.
func TestClaimMutexAccessDenied(t *testing.T) {
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;SY)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	mutex := `Local\Locksalot-test-` + randomToken(6)
	name, _ := windows.UTF16PtrFromString(mutex)
	h, err := windows.CreateMutex(&sa, false, name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if first, _ := claimMutex(mutex); first {
		t.Error("a second instance would start next to the first")
	}
}

func TestIsLegacyMagnetCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		`"C:\Apps\SirThor.exe" "%1"`:                   true,
		`"D:\my tools\sirthor.EXE" "%1"`:               true,
		`"C:\Apps\Locksalot.exe" "%1"`:                 false,
		`"C:\Program Files\Other\other.exe" "%1"`:      false,
		`"C:\Other\other.exe" "C:\x\SirThor.exe" "%1"`: false,
		`C:\Apps\SirThor.exe %1`:                       false,
		`"C:\SirThor.exe\other.exe" "%1"`:              false,
		``:                                             false,
	} {
		if got := isLegacyMagnetCommand(cmd); got != want {
			t.Errorf("%s: %v, want %v", cmd, got, want)
		}
	}
}

func TestSendToRunningInstanceReportsRefusal(t *testing.T) {
	ts := newTestServer(t, "", nil)
	st := &store{dir: t.TempDir()}
	if err := st.writeJSON(st.instancePath(), instanceInfo{Port: ts.srv.port, Token: ts.srv.token}); err != nil {
		t.Fatal(err)
	}
	if settled, msg := sendToRunningInstance(st, ""); !settled || msg != "" {
		t.Errorf("raise: settled %v, %q", settled, msg)
	}
	if settled, msg := sendToRunningInstance(st, "magnet:?xt=urn:btih:bad"); !settled || !strings.Contains(msg, "invalid magnet") {
		t.Errorf("bad magnet: settled %v, %q", settled, msg)
	}
}

// Sandboxed programs of the same user must not read the token.
func TestInstanceFileIsHiddenFromLowIntegrity(t *testing.T) {
	st := &store{dir: t.TempDir()}
	for range 2 {
		if err := st.writeInstance(instanceInfo{Port: 1, Token: "x"}); err != nil {
			t.Fatal(err)
		}
		sd, err := windows.GetNamedSecurityInfo(st.instancePath(), windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if s := sd.String(); !strings.Contains(s, "NR") || !strings.Contains(s, ";;;ME)") {
			t.Errorf("label %q", s)
		}
	}
	if b, err := os.ReadFile(st.instancePath()); err != nil || !strings.Contains(string(b), `"x"`) {
		t.Errorf("the app itself reads %q, %v", b, err)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name  string
		in    Settings
		check func(Settings) bool
	}{
		{"port 1023 resets", Settings{ListenPort: 1023}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"port 1024 kept", Settings{ListenPort: 1024}, func(s Settings) bool { return s.ListenPort == 1024 }},
		{"port 65535 kept", Settings{ListenPort: 65535}, func(s Settings) bool { return s.ListenPort == 65535 }},
		{"port 65536 resets", Settings{ListenPort: 65536}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"negative port resets", Settings{ListenPort: -1}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"negative rates become unlimited", Settings{DownKBps: -5, UpKBps: -1}, func(s Settings) bool { return s.DownKBps == 0 && s.UpKBps == 0 }},
		{"huge rates clamped", Settings{DownKBps: 1 << 62, UpKBps: 1 << 55}, func(s Settings) bool {
			return s.DownKBps == maxRateKBps && s.UpKBps == maxRateKBps
		}},
		{"unknown enums", Settings{Encryption: "none", SeedMode: "leech"}, func(s Settings) bool {
			return s.Encryption == "preferred" && s.SeedMode == "ratio"
		}},
		{"required encryption kept", Settings{Encryption: "required", SeedMode: "forever"}, func(s Settings) bool {
			return s.Encryption == "required" && s.SeedMode == "forever"
		}},
		{"empty dir gets default", Settings{}, func(s Settings) bool { return s.DownloadDir == defaultSettings().DownloadDir }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.in
			s.normalize()
			if !tt.check(s) {
				t.Errorf("normalize(%+v) = %+v", tt.in, s)
			}
		})
	}
}

func TestApplyLimitsMaxRate(t *testing.T) {
	e := &Engine{downLimit: newTestLimiter(), upLimit: newTestLimiter()}
	e.settings.DownKBps, e.settings.UpKBps = maxRateKBps, maxRateKBps
	e.applyLimits()
	if e.downLimit.Limit() <= 0 || e.downLimit.Burst() <= 0 {
		t.Fatalf("limiter stalled: limit %v burst %d", e.downLimit.Limit(), e.downLimit.Burst())
	}
}

func TestLoadSettingsMissingUsesDefaults(t *testing.T) {
	st := &store{dir: t.TempDir()}
	s, err := st.loadSettings()
	if err != nil || s.RequireVPN != defaultSettings().RequireVPN {
		t.Fatalf("loadSettings = %+v, %v", s, err)
	}
}

// R1: a damaged settings file must not switch the kill-switch off.
func TestLoadSettingsCorruptFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"syntax error", `{"requireVpn": tr`},
		{"empty file", ``},
		{"type error after valid fields", `{"vpnAdapter": "x", "requireVpn": "no"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &store{dir: t.TempDir()}
			writeFile(t, st.settingsPath(), tt.content)
			writeFile(t, st.settingsPath()+".corrupt", "older copy")

			s, err := st.loadSettings()
			var ce *errCorrupt
			if !errors.As(err, &ce) {
				t.Fatalf("error = %v, want errCorrupt", err)
			}
			if !s.RequireVPN || s.VPNAdapter != "" {
				t.Fatalf("settings not failing closed: %+v", s)
			}
			if b, _ := os.ReadFile(st.settingsPath() + ".corrupt"); string(b) != "older copy" {
				t.Error("an earlier .corrupt copy was overwritten")
			}
			if b, _ := os.ReadFile(st.settingsPath() + ".corrupt-1"); string(b) != tt.content {
				t.Errorf("damaged file not kept: %q", b)
			}
			if _, err := os.Stat(st.settingsPath() + ".tmp"); !os.IsNotExist(err) {
				t.Error("temporary file left behind")
			}
			// The next start must still fail closed, without the damaged file.
			again, err := st.loadSettings()
			if err != nil || !again.RequireVPN {
				t.Errorf("second load = %+v, %v", again, err)
			}
		})
	}
}

// The fail-closed copy is written before the damaged file is moved aside: if it cannot be written
// (disk full), the damaged file stays and the next start fails closed again.
func TestLoadSettingsCorruptReplacementFails(t *testing.T) {
	st := &store{dir: t.TempDir()}
	const damaged = `{"requireVpn": fal`
	writeFile(t, st.settingsPath(), damaged)
	// A folder in place of the temporary file makes the write fail, as a full disk would.
	writeFile(t, filepath.Join(st.settingsPath()+".tmp", "keep"), "")
	for i := range 2 {
		s, err := st.loadSettings()
		var ce *errCorrupt
		if !errors.As(err, &ce) || !s.RequireVPN {
			t.Fatalf("load %d = %+v, %v", i, s, err)
		}
		if b, _ := os.ReadFile(st.settingsPath()); string(b) != damaged {
			t.Fatalf("load %d: damaged file moved without a replacement: %q", i, b)
		}
		if st.corruptSettingsCopy() != "" {
			t.Fatalf("load %d: .corrupt copy made without a replacement", i)
		}
	}
}

// settings.json missing next to a .corrupt copy means the replacement never landed: still closed.
func TestLoadSettingsMissingAfterQuarantineFailsClosed(t *testing.T) {
	for _, name := range []string{"settings.json.corrupt", "settings.json.corrupt-3"} {
		t.Run(name, func(t *testing.T) {
			st := &store{dir: t.TempDir()}
			writeFile(t, filepath.Join(st.dir, name), "{")
			s, err := st.loadSettings()
			var ce *errCorrupt
			if !errors.As(err, &ce) || !s.RequireVPN {
				t.Fatalf("loadSettings = %+v, %v", s, err)
			}
			if s.VPNAdapter != "" || s.Incognito {
				t.Errorf("not the defaults: %+v", s)
			}
		})
	}
}

func TestLoadSettingsUnreadableFailsClosed(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if err := os.Mkdir(st.settingsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := st.loadSettings()
	if err == nil || !s.RequireVPN {
		t.Fatalf("loadSettings = %+v, %v", s, err)
	}
	if fi, err := os.Stat(st.settingsPath()); err != nil || !fi.IsDir() {
		t.Error("unreadable settings were moved or replaced")
	}
}

func TestLoadRecords(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if r, err := st.loadRecords(); r != nil || err != nil {
		t.Fatalf("missing file: %v, %v", r, err)
	}
	if err := st.saveRecords([]record{{InfoHash: "a"}}); err != nil {
		t.Fatal(err)
	}
	if r, err := st.loadRecords(); err != nil || len(r) != 1 {
		t.Fatalf("round trip: %v, %v", r, err)
	}
	if _, err := os.Stat(st.recordsPath() + ".tmp"); !os.IsNotExist(err) {
		t.Error("temporary file left behind")
	}

	writeFile(t, st.recordsPath(), `[{"infoHash": `)
	r, err := st.loadRecords()
	var ce *errCorrupt
	if r != nil || !errors.As(err, &ce) || ce.moved == "" {
		t.Fatalf("corrupt file: %v, %v", r, err)
	}
	if b, _ := os.ReadFile(filepath.Join(st.dir, "torrents.json.corrupt")); string(b) != `[{"infoHash": ` {
		t.Errorf("damaged library not kept: %q", b)
	}
}

func TestWriteJSONReplacesAtomically(t *testing.T) {
	st := &store{dir: t.TempDir()}
	p := filepath.Join(st.dir, "x.json")
	for _, v := range []int{1, 2} {
		if err := st.writeJSON(p, v); err != nil {
			t.Fatal(err)
		}
	}
	var got int
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &got); err != nil || got != 2 {
		t.Fatalf("content %q, %v", b, err)
	}
}

// Portable mode turns on with a Data folder next to the exe.
func TestPortableLayout(t *testing.T) {
	tests := []struct {
		name          string
		dirs, files   []string
		wantOK        bool
		wantData      string
		wantDownloads string
	}{
		{"not portable", nil, nil, false, "", ""},
		{"Downloads alone", []string{"Downloads"}, nil, false, "", ""},
		{"Data is a file", nil, []string{"Data"}, false, "", ""},
		{"Data", []string{"Data"}, nil, true, "Data", "Downloads"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range tt.dirs {
				if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range tt.files {
				writeFile(t, filepath.Join(dir, f), "")
			}
			var wantData, wantDownloads string
			if tt.wantOK {
				wantData, wantDownloads = filepath.Join(dir, tt.wantData), filepath.Join(dir, tt.wantDownloads)
			}
			data, downloads, ok := portableLayout(dir)
			if ok != tt.wantOK || data != wantData || downloads != wantDownloads {
				t.Errorf("portableLayout = %q, %q, %v; want %q, %q, %v", data, downloads, ok, wantData, wantDownloads, tt.wantOK)
			}
		})
	}
}

// The folder of SirThor becomes this app's one: losing it would lose the VPN requirement.
func TestAdoptLegacyData(t *testing.T) {
	const downloads = `C:\old downloads\SirThor`
	tests := []struct {
		name         string
		old, current map[string]string // files by name; nil means no folder
		wantMoved    bool
		wantDir      string // downloadDir in the settings in use, "" if none saved
		wantStub     bool   // SirThor's folder keeps a copy of the settings
	}{
		{"new user", nil, nil, false, "", false},
		{"torrents and settings", map[string]string{"torrents.json": "[]", "settings.json": `{"requireVpn":true,"downloadDir":"D:\\x"}`}, nil, true, `D:\x`, true},
		{"torrents, default settings", map[string]string{"torrents.json": "[]"}, nil, true, downloads, true},
		{"empty old folder", map[string]string{}, nil, true, "", false},
		{"unreadable settings set aside", map[string]string{"torrents.json": "[]", "settings.json.corrupt-20260101-000000": "{"}, nil, true, "", false},
		{"empty new folder", map[string]string{"torrents.json": "[]"}, map[string]string{}, true, downloads, true},
		{"already in use", map[string]string{"settings.json": `{"downloadDir":"D:\\x"}`}, map[string]string{"settings.json": `{"downloadDir":"E:\\y"}`}, false, `E:\y`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			old, dir := filepath.Join(base, "SirThor"), filepath.Join(base, "Locksalot")
			for folder, files := range map[string]map[string]string{old: tt.old, dir: tt.current} {
				if files == nil {
					continue
				}
				if err := os.MkdirAll(folder, 0o700); err != nil {
					t.Fatal(err)
				}
				for name, content := range files {
					writeFile(t, filepath.Join(folder, name), content)
				}
			}
			moved, err := adoptLegacyData(old, dir, downloads)
			if err != nil || moved != tt.wantMoved {
				t.Fatalf("moved %v, %v; want %v", moved, err, tt.wantMoved)
			}
			saved := func(folder string) string {
				b, err := os.ReadFile(filepath.Join(folder, "settings.json"))
				if err != nil {
					return ""
				}
				var s Settings
				if err := json.Unmarshal(b, &s); err != nil {
					t.Fatal(err)
				}
				return s.DownloadDir
			}
			if got := saved(dir); got != tt.wantDir {
				t.Errorf("download folder %q, want %q", got, tt.wantDir)
			}
			if _, err := os.Stat(filepath.Join(old, "settings.json")); (err == nil) != tt.wantStub {
				t.Errorf("settings left for SirThor: %v, want %v", err == nil, tt.wantStub)
			}
			if tt.wantMoved && tt.wantStub {
				// Deleting the new folder means starting over, not going back to the old settings.
				kept := dir + " kept"
				if err := os.Rename(dir, kept); err != nil {
					t.Fatal(err)
				}
				if moved, err := adoptLegacyData(old, dir, downloads); moved || err != nil {
					t.Errorf("old settings back after starting over: %v, %v", moved, err)
				}
				if err := os.Rename(kept, dir); err != nil {
					t.Fatal(err)
				}
			}
			if tt.wantMoved {
				if _, err := os.Stat(filepath.Join(old, "torrents.json")); err == nil {
					t.Error("history left in the old folder")
				}
				for name := range tt.old {
					if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
						t.Errorf("%s not moved", name)
					}
				}
			}
		})
	}
}

// A folder that cannot be moved stays in use: starting with new settings would drop the kill switch.
func TestAppDataDirFallsBackToLockedLegacyFolder(t *testing.T) {
	if _, _, ok := portableRoot(); ok {
		t.Skip("portable layout next to the test binary")
	}
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)
	old := filepath.Join(base, legacyName)
	writeFile(t, filepath.Join(old, "torrents.json"), "[]")
	f, err := os.Open(filepath.Join(old, "torrents.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir, moved, err := appDataDir()
	f.Close()
	if err != nil || moved || dir != old {
		t.Fatalf("locked: %q, %v, %v; want %q", dir, moved, err, old)
	}
	if got := runningDataDir(); got != old {
		t.Errorf("a second instance looks in %q, want %q", got, old)
	}

	want := filepath.Join(base, appName)
	if dir, moved, err = appDataDir(); err != nil || !moved || dir != want {
		t.Fatalf("unlocked: %q, %v, %v; want %q", dir, moved, err, want)
	}
	if got := runningDataDir(); got != want {
		t.Errorf("a second instance looks in %q, want %q", got, want)
	}
	if dir, moved, err = appDataDir(); err != nil || moved || dir != want {
		t.Errorf("next start: %q, %v, %v; want %q", dir, moved, err, want)
	}
}

func TestSaveRecordsSkipsUnchanged(t *testing.T) {
	st := &store{dir: t.TempDir()}
	recs := []record{{Magnet: "magnet:?xt=urn:btih:a"}}
	if err := st.saveRecords(recs); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(st.recordsPath()); err != nil {
		t.Fatal(err)
	}
	if err := st.saveRecords(recs); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.recordsPath()); err == nil {
		t.Error("unchanged records written again")
	}
	if err := st.clearHistory(); err != nil {
		t.Fatal(err)
	}
	if err := st.saveRecords(recs); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.recordsPath()); err != nil {
		t.Error("not written after the history was cleared")
	}
}

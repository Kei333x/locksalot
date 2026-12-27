package main

import (
	"bytes"
	"encoding/base32"
	"encoding/hex"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

func newTestLimiter() *rate.Limiter { return rate.NewLimiter(rate.Inf, 0) }

func TestNewEngineCorruptSettingsBlocks(t *testing.T) {
	st := &store{dir: t.TempDir()}
	writeFile(t, st.settingsPath(), `{"requireVpn": false,`)
	e := newEngine(st)
	if !e.settings.RequireVPN {
		t.Fatal("damaged settings left the kill-switch off")
	}
	if !strings.Contains(e.Snapshot().Warning, "Settings could not be read") {
		t.Errorf("no notice in the snapshot: %q", e.Snapshot().Warning)
	}

	prev := currentPlan.Load()
	defer currentPlan.Store(prev)
	e.settings.DownloadDir = t.TempDir()
	e.mu.Lock()
	e.startLocked()
	e.mu.Unlock()
	if e.state != "vpn-missing" || e.cl != nil || !currentPlan.Load().blocked {
		t.Fatalf("started with damaged settings: state %s", e.state)
	}
}

func TestNewEngineCorruptRecordsKept(t *testing.T) {
	st := &store{dir: t.TempDir()}
	writeFile(t, st.recordsPath(), `[{"infoHash"`)
	e := newEngine(st)
	e.mu.Lock()
	e.persistLocked()
	e.mu.Unlock()
	if b, _ := os.ReadFile(st.recordsPath() + ".corrupt"); string(b) != `[{"infoHash"` {
		t.Fatalf("damaged library lost: %q", b)
	}
	if !strings.Contains(e.Snapshot().Warning, "Torrent list") {
		t.Errorf("no notice in the snapshot: %q", e.Snapshot().Warning)
	}
}

func TestNewEngineUnreadableRecordsNotOverwritten(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if err := os.Mkdir(st.recordsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	e := newEngine(st)
	if !e.noPersist {
		t.Fatal("unreadable library would be overwritten")
	}
	e.mu.Lock()
	e.persistLocked()
	e.mu.Unlock()
	if fi, err := os.Stat(st.recordsPath()); err != nil || !fi.IsDir() {
		t.Error("unreadable library replaced")
	}
}

func TestVPNChanged(t *testing.T) {
	ip := netip.MustParseAddr("10.8.0.2")
	plan := &netPlan{bindIP: ip, ifIndex: 7}
	tests := []struct {
		name string
		a    adapter
		up   bool
		want bool
	}{
		{"same adapter", adapter{Index: 7, IPv4: []netip.Addr{ip}}, true, false},
		{"down", adapter{Index: 7, IPv4: []netip.Addr{ip}}, false, true},
		{"new address", adapter{Index: 7, IPv4: []netip.Addr{netip.MustParseAddr("10.8.0.3")}}, true, true},
		{"same address on another interface", adapter{Index: 9, IPv4: []netip.Addr{ip}}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vpnChanged(plan, tt.a, tt.up); got != tt.want {
				t.Errorf("vpnChanged = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRemoveAndResolvePendingReleaseLock(t *testing.T) {
	const ih = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	e := &Engine{
		st:           &store{dir: t.TempDir()},
		items:        map[string]*item{ih: {rec: record{InfoHash: ih}}},
		order:        []string{ih},
		verifyNeeded: map[string]bool{},
		pending:      []pendingAdd{{ID: "p1"}},
	}
	unlocked := func(step string) {
		t.Helper()
		if !e.mu.TryLock() {
			t.Fatalf("%s left the engine locked", step)
		}
		e.mu.Unlock()
	}
	if err := e.Remove("missing", false); err != errNotFound {
		t.Errorf("Remove(missing) = %v", err)
	}
	unlocked("Remove(missing)")
	if err := e.Remove(ih, false); err != nil || len(e.items) != 0 || len(e.order) != 0 {
		t.Errorf("Remove = %v, items %d", err, len(e.items))
	}
	unlocked("Remove")
	if err := e.ResolvePending("nope", false); err != errNotFound {
		t.Errorf("ResolvePending(nope) = %v", err)
	}
	if err := e.ResolvePending("p1", false); err != nil || len(e.pending) != 0 {
		t.Errorf("ResolvePending = %v, pending %d", err, len(e.pending))
	}
	unlocked("ResolvePending")
}

// Files Explorer parses on its own (desktop.ini, .url, ...) start deselected, once.
func TestWhenInfoDeselectsExplorerParsedFiles(t *testing.T) {
	root := t.TempDir()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = root
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   root,
		FilePathMaker:   func(o storage.FilePathMakerOpts) string { return safeRelPath(o.Info, o.File) },
		PieceCompletion: storage.NewMapPieceCompletion(),
		Logger:          slog.New(slog.DiscardHandler),
	})
	cfg.Slogger = slog.New(slog.DiscardHandler)
	cfg.NoDHT, cfg.DisableTCP, cfg.DisableUTP, cfg.DisableTrackers = true, true, true, true
	cfg.DisableIPv6, cfg.NoDefaultPortForwarding, cfg.DisableWebtorrent = true, true, true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	in := info("t", []string{"film.mkv"}, []string{"desktop.ini"}, []string{"sub", "x.url"})
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(in)}
	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	ih := tor.InfoHash().HexString()
	it := &item{rec: record{InfoHash: ih}, t: tor, marked: map[int]bool{}}
	e := &Engine{
		st: &store{dir: t.TempDir()}, root: root, settings: Settings{Incognito: true},
		items: map[string]*item{ih: it}, order: []string{ih}, verifyNeeded: map[string]bool{},
	}
	e.whenInfo(it, tor)
	if !it.ready || !it.rec.Screened || !slices.Equal(it.rec.Deselected, []int{1, 2}) {
		t.Fatalf("ready %v screened %v deselected %v", it.ready, it.rec.Screened, it.rec.Deselected)
	}
	// The user re-selects one: a later attach must not deselect it again.
	it.rec.Deselected = []int{2}
	e.whenInfo(it, tor)
	if !slices.Equal(it.rec.Deselected, []int{2}) {
		t.Errorf("user choice overridden: %v", it.rec.Deselected)
	}
}

// torrentBytes encodes a small two-file torrent as a .torrent file would hold it.
func torrentBytes(t *testing.T, name string) []byte {
	t.Helper()
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info(name, []string{"a.mkv"}, []string{"b.srt"}))}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newIdleEngine has no running client: with RequireVPN and no adapter nothing ever starts, so the
// tests open no connection.
func newIdleEngine(t *testing.T) *Engine {
	t.Helper()
	prev := currentPlan.Load()
	t.Cleanup(func() { currentPlan.Store(prev) })
	e := newEngine(&store{dir: t.TempDir()})
	e.settings.DownloadDir = t.TempDir()
	e.settings.RequireVPN = true
	e.setup = false // as if the settings had been saved once
	return e
}

func TestEngineClosedStaysClosed(t *testing.T) {
	e := newIdleEngine(t)
	e.Close()
	e.Close() // a second close (normal exit after WM_ENDSESSION) is harmless
	if !e.Closed() {
		t.Fatal("Closed() = false after Close")
	}
	if _, err := os.Stat(e.st.runningMarker()); !os.IsNotExist(err) {
		t.Error("running.lock left after a clean close")
	}
	s := e.Settings()
	s.RequireVPN = false
	if err := e.UpdateSettings(s); err != errClosing {
		t.Errorf("UpdateSettings after Close = %v", err)
	}
	if err := e.ClearHistory(); err != errClosing {
		t.Errorf("ClearHistory after Close = %v", err)
	}
	if _, err := e.QueueExternal("magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"); err != errClosing {
		t.Errorf("QueueExternal after Close = %v", err)
	}
	e.mu.Lock()
	e.settings.RequireVPN = false
	e.startLocked()
	started := e.cl != nil
	e.mu.Unlock()
	if started {
		e.mu.Lock()
		e.cl.Close()
		e.mu.Unlock()
		t.Fatal("client restarted after Close")
	}
}

func TestSetFileSelectedValidatesIndex(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{-1, 2, 1 << 30} {
		if err := e.SetFileSelected(ih, i, false); err == nil {
			t.Errorf("index %d accepted", i)
		}
	}
	if err := e.SetFileSelected(ih, 1, false); err != nil {
		t.Fatal(err)
	}
	if d := e.items[ih].rec.Deselected; !slices.Equal(d, []int{1}) {
		t.Errorf("deselected %v, want [1]", d)
	}

	// Without metadata there is no file list to choose from.
	const magnetIH = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	if _, err := e.AddMagnet("magnet:?xt=urn:btih:" + magnetIH); err != nil {
		t.Fatal(err)
	}
	if err := e.SetFileSelected(magnetIH, 0, false); err == nil || len(e.items[magnetIH].rec.Deselected) != 0 {
		t.Errorf("selection changed without metadata: %v %v", err, e.items[magnetIH].rec.Deselected)
	}
}

func TestReAddRefusedWhileDeleting(t *testing.T) {
	e := newIdleEngine(t)
	data := torrentBytes(t, "t")
	ih, err := e.AddTorrentFile(data)
	if err != nil {
		t.Fatal(err)
	}
	// What Remove(ih, true) leaves behind while its goroutine deletes the files.
	e.mu.Lock()
	delete(e.items, ih)
	e.order = nil
	e.deleting = map[string]bool{ih: true}
	e.mu.Unlock()
	if _, err := e.AddTorrentFile(data); err != errStillDeleting {
		t.Errorf("re-add during deletion = %v", err)
	}
	e.doneDeleting(ih)
	if _, err := e.AddTorrentFile(data); err != nil {
		t.Errorf("re-add after deletion = %v", err)
	}
}

func TestRemoveWithFilesClearsDeleting(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	e.items[ih].rec.Fresh = false // as after its first start
	writeFile(t, filepath.Join(e.settings.DownloadDir, "t", "a.mkv"), "x")
	if err := e.Remove(ih, true); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		e.mu.Lock()
		busy := e.deleting[ih]
		e.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("deletion never finished")
}

// Leaving incognito must not write the torrents added during it: not in torrents.json, not as
// .torrent files.
func TestLeavingIncognitoForgetsItsTorrents(t *testing.T) {
	e := newIdleEngine(t)
	kept, err := e.AddTorrentFile(torrentBytes(t, "kept"))
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	secret, err := e.AddTorrentFile(torrentBytes(t, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	s := e.Settings()
	s.Incognito = false
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(e.st.recordsPath())
	if strings.Contains(string(b), secret) || !strings.Contains(string(b), kept) {
		t.Errorf("torrents.json after incognito: %s", b)
	}
	if _, err := os.Stat(e.st.torrentFile(secret)); !os.IsNotExist(err) {
		t.Error("incognito torrent saved as a .torrent file")
	}
	if _, ok := e.items[secret]; ok || slices.Contains(e.order, secret) {
		t.Error("incognito torrent still listed")
	}
}

// The UI asks before leaving incognito, so it needs to know how many torrents would go.
func TestSnapshotCountsIncognitoTorrents(t *testing.T) {
	e := newIdleEngine(t)
	if _, err := e.AddTorrentFile(torrentBytes(t, "kept")); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	if _, err := e.AddTorrentFile(torrentBytes(t, "secret")); err != nil {
		t.Fatal(err)
	}
	if n := e.Snapshot().IncogTorrents; n != 1 {
		t.Fatalf("incognito torrents %d, want 1", n)
	}
	s := e.Settings()
	s.Incognito = false
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	if n := e.Snapshot().IncogTorrents; n != 0 {
		t.Errorf("incognito torrents %d after leaving incognito", n)
	}
}

// Settings that cannot be saved change nothing: the UI shows the error, and the torrents added in
// incognito are still there.
func TestUpdateSettingsSaveFailsWithoutSideEffects(t *testing.T) {
	e := newIdleEngine(t)
	e.mu.Lock()
	e.settings.Incognito = true
	e.mu.Unlock()
	secret, err := e.AddTorrentFile(torrentBytes(t, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	// A non-empty folder in place of the temporary file: the save fails, as on a full disk.
	writeFile(t, filepath.Join(e.st.settingsPath()+".tmp", "keep"), "")

	before := e.Settings()
	s := before
	s.Incognito = false
	s.DownKBps = 100
	if err := e.UpdateSettings(s); err == nil {
		t.Fatal("UpdateSettings succeeded without saving")
	}
	if got := e.Settings(); got != before {
		t.Errorf("settings applied without being saved: %+v", got)
	}
	if e.downLimit.Limit() == 100*1024 {
		t.Error("rate limit applied without being saved")
	}
	if _, ok := e.items[secret]; !ok || !slices.Contains(e.order, secret) {
		t.Error("incognito torrent removed although the settings were not saved")
	}
}

func TestClearHistoryKeepsVPNMissing(t *testing.T) {
	e := newIdleEngine(t)
	e.mu.Lock()
	e.startLocked()
	state := e.state
	e.mu.Unlock()
	if state != "vpn-missing" {
		t.Fatalf("state %s", state)
	}
	if err := e.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	// "stopped" would end the automatic retry in checkVPNLocked.
	if e.state != "vpn-missing" || e.cl != nil {
		t.Errorf("state %s after ClearHistory", e.state)
	}
}

func TestParseMagnetCases(t *testing.T) {
	const hexHash = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"
	raw, _ := hex.DecodeString(hexHash)
	b32 := base32.StdEncoding.EncodeToString(raw)
	prefix := "magnet:?xt=urn:btih:"
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"hex", prefix + hexHash, false},
		{"base32", prefix + b32, false},
		{"base32 lower case is refused", prefix + strings.ToLower(b32), true},
		{"upper case hash", prefix + strings.ToUpper(hexHash), false},
		{"upper case scheme", "MAGNET:?xt=urn:btih:" + hexHash, false},
		{"mixed case scheme", "MaGnEt:?xt=urn:btih:" + hexHash, false},
		{"upper case urn namespace is refused", "magnet:?xt=urn:BTIH:" + hexHash, true},
		{"leading whitespace", " \t\r\n" + prefix + hexHash, false},
		{"trailing whitespace", prefix + hexHash + " \n", false},
		{"with tracker and name", prefix + hexHash + "&dn=a+b&tr=udp%3A%2F%2Ftracker.example%3A80", false},
		{"btmh only", "magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32), true},
		{"zero hash", prefix + strings.Repeat("0", 40), true},
		{"zero base32", prefix + strings.Repeat("A", 32), true},
		{"empty", "", true},
		{"scheme only", "magnet:", true},
		{"no xt", "magnet:?dn=x", true},
		{"short hash", prefix + hexHash[:39], true},
		{"long hash", prefix + hexHash + "0", true},
		{"non hex", prefix + strings.Repeat("z", 40), true},
		{"http", "http://example.com/" + hexHash, true},
		{"magnet without question mark", "magnet:xt=urn:btih:" + hexHash, true},
		{"len exactly max", prefix + hexHash + "&dn=" + strings.Repeat("a", maxMagnetLen-len(prefix)-len(hexHash)-4), false},
		{"len max plus one", prefix + hexHash + "&dn=" + strings.Repeat("a", maxMagnetLen-len(prefix)-len(hexHash)-3), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "len exactly max" && len(tt.in) != maxMagnetLen {
				t.Fatalf("test input is %d bytes, want %d", len(tt.in), maxMagnetLen)
			}
			spec, err := parseMagnet(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && (spec.InfoHash.IsZero() || spec.InfoHash.HexString() != hexHash) {
				t.Errorf("infohash = %s, want %s", spec.InfoHash.HexString(), hexHash)
			}
		})
	}
}

func FuzzParseMagnet(f *testing.F) {
	for _, s := range []string{
		"", "magnet:?", "magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&dn=x&tr=udp://a:1",
		"MAGNET:?xt=urn:btih:" + strings.Repeat("A", 32), "magnet:?xt=urn:btih:" + strings.Repeat("0", 40),
		"magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32), "magnet:?xt=urn:btih:%zz&xt=&&&=",
		"magnet:?xt.1=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&xs=http://x&so=1-3&x.pe=1.2.3.4:5",
		"  \x00\xff magnet:?xt=urn:btih:", strings.Repeat("magnet:?", maxMagnetLen/8+2),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		spec, err := parseMagnet(in)
		if err == nil && (spec == nil || spec.InfoHash.IsZero()) {
			t.Fatalf("%q accepted with a zero infohash", in)
		}
	})
}

// newOfflineTorrent adds a one-file torrent with metadata to a client without any network.
func newOfflineTorrent(t *testing.T, content ...string) (*Engine, *item) {
	t.Helper()
	root := t.TempDir()
	for _, c := range content {
		writeFile(t, filepath.Join(root, "t", "film.mkv"), c)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = root
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   root,
		FilePathMaker:   func(o storage.FilePathMakerOpts) string { return safeRelPath(o.Info, o.File) },
		PieceCompletion: storage.NewMapPieceCompletion(),
		Logger:          slog.New(slog.DiscardHandler),
	})
	cfg.Slogger = slog.New(slog.DiscardHandler)
	cfg.NoDHT, cfg.DisableTCP, cfg.DisableUTP, cfg.DisableTrackers = true, true, true, true
	cfg.DisableIPv6, cfg.NoDefaultPortForwarding, cfg.DisableWebtorrent = true, true, true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	tor, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info("t", []string{"film.mkv"}))})
	if err != nil {
		t.Fatal(err)
	}
	ih := tor.InfoHash().HexString()
	it := &item{rec: record{InfoHash: ih}, t: tor, ready: true, marked: map[int]bool{}}
	e := &Engine{
		st: &store{dir: t.TempDir()}, root: root, settings: Settings{Incognito: true, SeedMode: "stop"},
		items: map[string]*item{ih: it}, order: []string{ih}, verifyNeeded: map[string]bool{},
	}
	return e, it
}

// Resuming a torrent whose seeding is over must not reopen the connections the policy closed.
func TestResumeKeepsSeedPolicy(t *testing.T) {
	e, it := newOfflineTorrent(t, "x") // the whole file is there
	e.mu.Lock()
	e.seedPolicyLocked(it, 1)
	e.mu.Unlock()
	if !it.seedDone {
		t.Fatal("seed policy not applied")
	}
	for _, paused := range []bool{true, false} {
		if err := e.SetPaused(it.rec.InfoHash, paused); err != nil {
			t.Fatal(err)
		}
	}
	if n := it.t.SetMaxEstablishedConns(0); n != 0 {
		t.Errorf("%d connections allowed after pause and resume, want 0", n)
	}
}

// A file that went missing after seeding ended is downloaded again, so it needs connections.
func TestIncompleteAgainReopensConnections(t *testing.T) {
	e, it := newOfflineTorrent(t)
	e.mu.Lock()
	e.seedPolicyLocked(it, 1)
	e.refreshLocked()
	e.mu.Unlock()
	if it.seedDone {
		t.Error("still marked as done while a file is incomplete")
	}
	if n := it.t.SetMaxEstablishedConns(0); n != defaultMaxConns {
		t.Errorf("%d connections allowed, want %d", n, defaultMaxConns)
	}
}

// Two torrents can hold the same content under the same names: removing one with its files must
// leave the files of the other.
func TestRemoveKeepsFilesOfOtherTorrent(t *testing.T) {
	e := newIdleEngine(t)
	root := e.settings.DownloadDir
	encode := func(in *metainfo.Info) []byte {
		var buf bytes.Buffer
		if err := (&metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(in)}).Write(&buf); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	first, err := e.AddTorrentFile(encode(info("same", []string{"shared.mkv"}, []string{"only-first.srt"})))
	if err != nil {
		t.Fatal(err)
	}
	// A list saved before overlaps were refused can hold both.
	second := encode(info("same", []string{"Shared.mkv"}))
	if _, err := e.AddTorrentFile(second); err == nil {
		t.Fatal("a torrent writing another one's files was accepted")
	}
	e.items["legacy"] = &item{mi: second, marked: map[int]bool{}}
	e.items[first].rec.Fresh = false // as after its first start
	shared, own := filepath.Join(root, "same", "shared.mkv"), filepath.Join(root, "same", "only-first.srt")
	writeFile(t, shared, "x")
	writeFile(t, own, "x")
	if err := e.Remove(first, true); err != nil {
		t.Fatal(err)
	}
	waitDeleted(t, e, first)
	if _, err := os.Stat(shared); err != nil {
		t.Errorf("file of the other torrent deleted: %v", err)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("own file still there: %v", err)
	}
}

func waitDeleted(t *testing.T, e *Engine, ih string) {
	t.Helper()
	for range 500 {
		e.mu.Lock()
		busy := e.deleting[ih]
		e.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("deletion never finished")
}

// Removing a torrent also forgets its infohash in the piece database, with the client stopped too.
func TestRemoveForgetsPieceState(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	var h metainfo.Hash
	if err := h.FromHexString(ih); err != nil {
		t.Fatal(err)
	}
	e.items[ih].rec.Fresh = false
	open := func() storage.PieceCompletion {
		t.Helper()
		pc, err := storage.NewBoltPieceCompletion(e.st.completionDir())
		if err != nil {
			t.Fatal(err)
		}
		return pc
	}
	// Download the only piece through the real storage, so that it lands in the database.
	in := info("t", []string{"a.mkv"}, []string{"b.srt"})
	pc := open()
	fs := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: t.TempDir(), PieceCompletion: pc, Logger: slog.New(slog.DiscardHandler)})
	ts, err := fs.OpenTorrent(t.Context(), in, h)
	if err != nil {
		t.Fatal(err)
	}
	piece := ts.Piece(in.Piece(0))
	if _, err := piece.WriteAt([]byte("xx"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	ts.Close()
	fs.Close()
	key := metainfo.PieceKey{InfoHash: h, Index: 0}
	pc = open()
	if c, _ := pc.Get(key); !c.Ok {
		t.Fatal("the piece never reached the database: the test proves nothing")
	}
	pc.Close()
	if err := e.Remove(ih, false); err != nil {
		t.Fatal(err)
	}
	pc = open()
	defer pc.Close()
	if c, _ := pc.Get(key); c.Ok {
		t.Error("infohash still in the piece database after the removal")
	}
}

// Clearing the history also takes the damaged copies of the list, and lets it be saved again.
func TestClearHistoryRemovesSetAsideLists(t *testing.T) {
	st := &store{dir: t.TempDir()}
	writeFile(t, st.recordsPath(), `[{"infoHash"`)
	writeFile(t, st.recordsPath()+".tmp", "secret")
	writeFile(t, st.settingsPath()+".corrupt", "kept: it holds the start closed")
	e := newEngine(st)
	e.noPersist = true
	if err := e.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{st.recordsPath() + ".corrupt", st.recordsPath() + ".tmp"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left after clearing the history", filepath.Base(p))
		}
	}
	if _, err := os.Stat(st.settingsPath() + ".corrupt"); err != nil {
		t.Errorf("settings copy removed: %v", err)
	}
	if e.noPersist || strings.Contains(e.Snapshot().Warning, "Torrent list") {
		t.Error("the list is still not saved after clearing the history")
	}
}

// A folder swapped for a junction after the download must not lead the deletion outside.
func TestDeleteDataStopsAtJunction(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "f.bin")
	writeFile(t, victim, "x")
	link := filepath.Join(root, "t")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v %s", err, out)
	}
	deleteData(root, []string{filepath.Join(link, "f.bin")})
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("file outside the download folder deleted: %v", err)
	}
}

// The cached address belongs to one connection: with the VPN gone it is not shown any more.
func TestPublicIPCacheNotReusedWithoutVPN(t *testing.T) {
	e := newIdleEngine(t)
	e.publicIP, e.publicIPAt = "203.0.113.7", time.Now()
	if ip, err := e.PublicIP(t.Context()); err == nil {
		t.Errorf("cached address %s returned without the VPN", ip)
	}
}

// The library skips its blocklist for a peer whose port is not a number: a magnet could make the
// app contact this computer or the router.
func TestFilterSpecPeerAddrs(t *testing.T) {
	const public = "93.184.215.14:6881"
	tests := []struct {
		name     string
		addr     string
		allowLAN bool
		want     bool
	}{
		{"public", public, false, true},
		{"loopback with a named port", "127.0.0.1:http", false, false},
		{"public with a named port", "93.184.215.14:http", false, false},
		{"loopback name", "localhost:8080", false, false},
		{"router name", "router.lan:80", true, false},
		{"short loopback form", "127.1:80", false, false},
		{"loopback", "127.0.0.1:80", true, false},
		{"mapped loopback", "[::ffff:127.0.0.1]:80", true, false},
		{"IPv6", "[2606:4700::1111]:80", false, false},
		{"LAN", "192.168.1.1:80", false, false},
		{"LAN allowed", "192.168.1.1:80", true, true},
		{"no port", "93.184.215.14", false, false},
		{"port zero", "93.184.215.14:0", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := parseMagnet("magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c&x.pe=" + tt.addr)
			if err != nil {
				t.Fatal(err)
			}
			filterSpec(spec, tt.allowLAN)
			if got := len(spec.PeerAddrs) == 1; got != tt.want {
				t.Errorf("kept = %v, want %v", got, tt.want)
			}
		})
	}
}

// A file that was there before the torrent belongs to the user: adding is refused, and removing a
// torrent that never started deletes nothing.
func TestExistingFilesAreNotTheTorrents(t *testing.T) {
	e := newIdleEngine(t)
	mine := filepath.Join(e.settings.DownloadDir, "t", "a.mkv")
	writeFile(t, mine, "x") // the size the torrent declares
	if _, err := e.AddTorrentFile(torrentBytes(t, "t")); err == nil {
		t.Fatal("torrent added over an existing file")
	}
	if err := os.Remove(mine); err != nil {
		t.Fatal(err)
	}
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, mine, "x")
	if err := e.Remove(ih, true); err != nil {
		t.Fatal(err)
	}
	waitDeleted(t, e, ih)
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("file the torrent never wrote was deleted: %v", err)
	}
}

// Only the torrents still to be checked are named at exit: one that cannot finish must not have
// the whole list checked at every start.
func TestRunningMarkerNamesWhatIsLeft(t *testing.T) {
	st := &store{dir: t.TempDir()}
	const a, b = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const dead = "cccccccccccccccccccccccccccccccccccccccc"
	recs := []record{{InfoHash: a}, {InfoHash: b}, {InfoHash: dead, Magnet: "magnet:?xt=urn:btih:" + dead}}
	if err := st.saveRecords(recs); err != nil {
		t.Fatal(err)
	}
	writeFile(t, st.runningMarker(), "") // a crash
	e := newEngine(st)
	if len(e.verifyNeeded) != 2 || e.verifyNeeded[dead] {
		t.Fatalf("after a crash: %v", e.verifyNeeded)
	}
	delete(e.verifyNeeded, a)
	e.Close()
	e = newEngine(st)
	if len(e.verifyNeeded) != 1 || !e.verifyNeeded[b] {
		t.Errorf("after a clean exit: %v, want only b", e.verifyNeeded)
	}
	delete(e.verifyNeeded, b)
	e.Close()
	if _, err := os.Stat(st.runningMarker()); !os.IsNotExist(err) {
		t.Error("marker left with nothing to check")
	}
}

// Entering incognito deletes the saved .torrent files: the ones not read yet must survive in memory.
func TestEnteringIncognitoKeepsStoppedTorrents(t *testing.T) {
	e := newIdleEngine(t)
	ih, err := e.AddTorrentFile(torrentBytes(t, "t"))
	if err != nil {
		t.Fatal(err)
	}
	e.items[ih].mi = nil // as after a start without the VPN
	s := e.Settings()
	s.Incognito = true
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	if e.items[ih].mi == nil {
		t.Error("torrent lost on entering incognito")
	}
	if _, err := os.Stat(e.st.torrentFile(ih)); !os.IsNotExist(err) {
		t.Error("saved .torrent left in incognito")
	}
}

// A full disk must be visible, not look like a slow download.
func TestWriteFailedPauses(t *testing.T) {
	e, it := newOfflineTorrent(t)
	e.writeFailed(it, it.t, os.ErrPermission)
	if !it.rec.Paused || !strings.Contains(it.err, "could not be written") {
		t.Errorf("paused %v, error %q", it.rec.Paused, it.err)
	}
}

func TestRunMarkGivesUp(t *testing.T) {
	e, it := newOfflineTorrent(t)
	job := markJob{it: it, file: 0, path: filepath.Join(t.TempDir(), "missing")}
	for i := range maxMarkTries {
		it.marked[0] = true
		e.runMark(job)
		if last := i == maxMarkTries-1; it.marked[0] != last {
			t.Fatalf("attempt %d: queued again = %v", i+1, !it.marked[0])
		}
	}
}

func TestNoFilesSelectedState(t *testing.T) {
	e, it := newOfflineTorrent(t)
	it.rec.Deselected = []int{0}
	e.mu.Lock()
	e.refreshLocked()
	e.mu.Unlock()
	if s := e.views[0].State; s != "nofiles" {
		t.Errorf("state %q, want nofiles", s)
	}
}

// Windows gives a file the space up to its highest written byte, so only the rest is still needed.
func TestSpaceCheckCountsAllocatedPart(t *testing.T) {
	prev := freeSpaceIn
	t.Cleanup(func() { freeSpaceIn = prev })
	freeSpaceIn = func(string) (uint64, error) { return 0, nil }

	e, it := newOfflineTorrent(t)
	ih := it.rec.InfoHash
	if err := e.SetPaused(ih, false); err != nil {
		t.Fatal(err)
	}
	if !it.rec.Paused || !strings.Contains(it.err, "Not enough disk space") {
		t.Fatalf("resumed on a full disk: paused %v, %q", it.rec.Paused, it.err)
	}

	length := it.t.Files()[0].Length()
	writeFile(t, filepath.Join(e.root, "t", "film.mkv.part"), strings.Repeat("x", int(length)))
	if err := e.SetPaused(ih, false); err != nil {
		t.Fatal(err)
	}
	if it.rec.Paused || it.err != "" {
		t.Errorf("paused although its space is already taken: %q", it.err)
	}
}

// With the client stopped (VPN down) the list still says what is paused and how far it got.
func TestViewsWhileStopped(t *testing.T) {
	e, it := newOfflineTorrent(t, "x")
	ih := it.rec.InfoHash
	e.mu.Lock()
	e.refreshLocked()
	size := e.views[0].Size
	it.t = nil
	e.refreshLocked()
	e.mu.Unlock()
	v := e.Snapshot(ih).Torrents[0]
	if v.State != "stopped" || !v.HasInfo || size == 0 || v.Size != size || v.Done != size || len(v.Files) != 1 {
		t.Fatalf("stopped view %+v", v)
	}
	if err := e.SetPaused(ih, true); err != nil {
		t.Fatal(err)
	}
	if v := e.Snapshot(ih).Torrents[0]; v.State != "paused" {
		t.Errorf("state %q after a pause, want paused", v.State)
	}
	it.rec.Paused, it.err = false, "rejected"
	e.mu.Lock()
	e.refreshLocked()
	e.mu.Unlock()
	if v := e.Snapshot(ih).Torrents[0]; v.State != "error" {
		t.Errorf("state %q, want error", v.State)
	}
}

func TestFileOfPausedTorrent(t *testing.T) {
	for _, complete := range []bool{true, false} {
		var content []string
		if complete {
			content = []string{"x"}
		}
		e, it := newOfflineTorrent(t, content...)
		it.rec.Paused = true
		_, err := e.File(it.rec.InfoHash, 0)
		if want := !complete; (err != nil) != want {
			t.Errorf("complete %v: %v", complete, err)
		}
	}
}

// Entering incognito deletes the saved .torrent files; leaving it must bring them back even if the
// client cannot start, or the torrents could not be read at the next launch.
func TestLeavingIncognitoSavesTorrentFiles(t *testing.T) {
	e := newIdleEngine(t)
	data := bencode.MustMarshal(metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info("t", []string{"film.mkv"}))})
	ih, err := e.AddTorrentFile(data)
	if err != nil {
		t.Fatal(err)
	}
	s := e.Settings()
	s.RequireVPN, s.VPNAdapter = true, "no such adapter"
	for _, incognito := range []bool{true, false} {
		s.Incognito = incognito
		if err := e.UpdateSettings(s); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(e.st.torrentFile(ih)); (err == nil) == incognito {
			t.Errorf("incognito %v: .torrent saved %v", incognito, err == nil)
		}
	}
}

// On the first start nothing may leave before the user has chosen how to connect: joining the DHT
// would already show the real address.
func TestFirstStartWaitsForSettings(t *testing.T) {
	prev := currentPlan.Load()
	t.Cleanup(func() { currentPlan.Store(prev) })
	e := newEngine(&store{dir: t.TempDir()})
	t.Cleanup(e.Close)
	e.mu.Lock()
	e.startLocked()
	e.mu.Unlock()
	if e.Snapshot().State != "setup" || e.cl != nil || currentPlan.Load() != blockedPlan {
		t.Fatalf("state %q, client %v", e.Snapshot().State, e.cl != nil)
	}
	if _, err := e.PublicIP(t.Context()); err == nil {
		t.Error("public IP asked before a connection was chosen")
	}
	// Leaving without saving writes the torrent list: that is not a choice.
	if _, err := e.AddMagnet("magnet:?xt=urn:btih:" + strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	e.Close()
	e = newEngine(e.st)
	t.Cleanup(e.Close)
	if !exists(e.st.recordsPath()) || !e.setup {
		t.Fatalf("list saved %v, setup %v at the second start", exists(e.st.recordsPath()), e.setup)
	}
	s := e.Settings()
	s.DownloadDir, s.RequireVPN, s.VPNAdapter = t.TempDir(), true, "no such adapter"
	if err := e.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}
	if got := e.Snapshot().State; got != "vpn-missing" {
		t.Errorf("state %q after saving, want vpn-missing", got)
	}
	again := newEngine(e.st)
	t.Cleanup(again.Close)
	if again.setup {
		t.Error("asked again at the next start")
	}
	// Settings written while taking over SirThor's folder are not a choice either.
	st := &store{dir: t.TempDir()}
	writeFile(t, st.recordsPath(), "[]")
	if err := st.pinDownloads(`C:\old downloads`); err != nil {
		t.Fatal(err)
	}
	pinned := newEngine(st)
	t.Cleanup(pinned.Close)
	if !pinned.setup || pinned.Settings().DownloadDir != `C:\old downloads` {
		t.Errorf("setup %v, download folder %s", pinned.setup, pinned.Settings().DownloadDir)
	}
}

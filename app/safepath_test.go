package main

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func FuzzSanitizeComponent(f *testing.F) {
	for _, s := range []string{
		"", ".", "..", "CON", "con .txt", "COM¹.log", "a\u202egpj.exe", "file.txt::$DATA", "\xff\xfe",
		strings.Repeat("x", 175) + ".exe." + strings.Repeat("a", 20),
		"CON" + strings.Repeat(" ", 200) + "b",
		strings.Repeat("à", 100) + "." + strings.Repeat("é", 10),
		"e\u0301\u00ad\u0301", " . . ", "0~~0",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := sanitizeComponent(in)
		switch {
		case out == "" || out == "." || out == "..":
			t.Fatalf("%q -> %q", in, out)
		case !utf8.ValidString(out):
			t.Fatalf("%q -> invalid UTF-8 %q", in, out)
		case len(out) > maxComponentLen:
			t.Fatalf("%q -> %d bytes", in, len(out))
		case strings.ContainsAny(out, `<>:"/\|?*`):
			t.Fatalf("%q -> forbidden character in %q", in, out)
		case strings.HasSuffix(out, ".") || strings.HasSuffix(out, " ") || strings.HasPrefix(out, " "):
			t.Fatalf("%q -> %q, which Windows would trim", in, out)
		case isReservedName(out):
			t.Fatalf("%q -> device name %q", in, out)
		}
		for _, r := range out {
			if r < 0x20 || r == 0x7f || isInvisibleOrBidi(r) {
				t.Fatalf("%q -> hidden character %U in %q", in, r, out)
			}
		}
		if again := sanitizeComponent(out); again != out {
			t.Fatalf("not idempotent: %q -> %q -> %q", in, out, again)
		}
	})
}

func TestTorrentDirNameNameless(t *testing.T) {
	a := info("-", []string{"x"})
	b := info("", []string{"x"})
	b.Pieces = []byte(strings.Repeat("\x01", 20))
	dots := info("..", []string{"x"})
	for _, in := range []*metainfo.Info{a, b, dots} {
		rel := safeRelPath(in, &in.Files[0])
		dir := strings.Split(rel, string(filepath.Separator))[0]
		if !strings.HasPrefix(dir, "unnamed") || len(strings.Split(rel, string(filepath.Separator))) != 2 {
			t.Errorf("name %q stored at %q: want its own folder", in.Name, rel)
		}
	}
	if torrentDirName(a) == torrentDirName(b) {
		t.Error("two nameless torrents with different content share a folder")
	}
	single := &metainfo.Info{Name: "-", PieceLength: 1 << 18, Length: 5, Pieces: make([]byte, 20)}
	files := single.UpvertedFiles()
	if rel := safeRelPath(single, &files[0]); rel != torrentDirName(single) {
		t.Errorf("nameless single file stored at %q", rel)
	}
	if got := torrentDirName(info("film", []string{"x"})); got != "film" {
		t.Errorf("named torrent folder = %q", got)
	}
}

func TestValidateInfoLimits(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name   string
		modify func(*metainfo.Info)
	}{
		{"negative file length", func(in *metainfo.Info) { in.Files[0].Length = -1 }},
		{"negative total length", func(in *metainfo.Info) { in.Files = nil; in.Length = -5 }},
		{"piece length over 256 MiB", func(in *metainfo.Info) { in.PieceLength = 256<<20 + 1 }},
		{"piece length under 16 KiB", func(in *metainfo.Info) { in.PieceLength = 16<<10 - 1 }},
		{"piece length zero", func(in *metainfo.Info) { in.PieceLength = 0 }},
		{"piece length negative", func(in *metainfo.Info) { in.PieceLength = -1 << 20 }},
		{"total length overflows", func(in *metainfo.Info) {
			in.Files = []metainfo.FileInfo{{Path: []string{"a"}, Length: math.MaxInt64}, {Path: []string{"b"}, Length: 1}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := info("t", []string{"a"})
			tt.modify(in)
			if err := validateInfo(in, root); err == nil {
				t.Error("accepted")
			}
		})
	}
	// BEP 3 does not require a power of two, and some legitimate torrents use other sizes.
	for _, n := range []int64{16 << 10, 3 << 16, 64 << 20, 256 << 20} {
		ok := info("t", []string{"a"})
		ok.PieceLength = n
		if err := validateInfo(ok, root); err != nil {
			t.Errorf("%d-byte pieces rejected: %v", n, err)
		}
	}
}

func zeroLengthInfo() *metainfo.Info {
	in := info("t", []string{"data.bin"})
	in.Files = append(in.Files, metainfo.FileInfo{Path: []string{"empty.txt"}, Length: 0})
	return in
}

func TestValidateInfoZeroLengthOverExistingFile(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, target string)
		wantErr bool
	}{
		{"missing", func(*testing.T, string) {}, false},
		{"existing empty", func(t *testing.T, p string) { writeFile(t, p, "") }, false},
		{"existing with data", func(t *testing.T, p string) { writeFile(t, p, "keep me") }, true},
		{"existing directory", func(t *testing.T, p string) {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.prepare(t, filepath.Join(root, "t", "empty.txt"))
			err := validateInfo(zeroLengthInfo(), root)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateInfo = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A magnet's metadata reaches the storage before whenInfo runs: the storage itself must refuse
// it before creating any file.
func TestValidatingStorageRefusesBeforeCreatingFiles(t *testing.T) {
	root := t.TempDir()
	var rejected []metainfo.Hash
	s := validatingStorage{
		ClientImplCloser: storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   root,
			FilePathMaker:   func(o storage.FilePathMakerOpts) string { return safeRelPath(o.Info, o.File) },
			PieceCompletion: storage.NewMapPieceCompletion(),
		}),
		root:     root,
		onReject: func(ih metainfo.Hash, _ error) { rejected = append(rejected, ih) },
	}
	defer s.Close()
	ih := metainfo.Hash{1}

	bad := zeroLengthInfo()
	bad.Files = append(bad.Files, metainfo.FileInfo{Path: []string{"A.txt"}, Length: 1}, metainfo.FileInfo{Path: []string{"a.txt"}, Length: 1})
	if _, err := s.OpenTorrent(context.Background(), bad, ih); err == nil {
		t.Fatal("colliding torrent opened")
	}
	if len(rejected) != 1 || rejected[0] != ih {
		t.Fatalf("onReject calls = %v", rejected)
	}
	if _, err := os.Stat(filepath.Join(root, "t")); !os.IsNotExist(err) {
		t.Fatalf("storage wrote before validation: %v", err)
	}

	good := zeroLengthInfo()
	ts, err := s.OpenTorrent(context.Background(), good, ih)
	if err != nil {
		t.Fatalf("valid torrent refused: %v", err)
	}
	defer ts.Close()
	if _, err := os.Stat(filepath.Join(root, "t", "empty.txt")); err != nil {
		t.Errorf("empty file not created inside the torrent folder: %v", err)
	}
}

func TestCheckDownloadRootRejectsNonLocalPaths(t *testing.T) {
	for _, p := range []string{`\\server\share\Locksalot`, `\\?\C:\Locksalot`, `\\.\C:\Locksalot`, `//server/share/x`, `relative\dir`, ""} {
		if _, err := checkDownloadRoot(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if _, err := checkDownloadRoot(t.TempDir()); err != nil {
		t.Errorf("local folder rejected: %v", err)
	}
}

func TestIsDangerousExtended(t *testing.T) {
	for _, n := range []string{
		"a.msc", "a.xll", "a.appinstaller", "a.appref-ms", "a.diagcab", "a.rdp", "a.wsc", "a.htm",
		"a.HTML", "a.svg", "a.mht", "a.url", "a.lnk", "a.scf", "a.library-ms", "a.searchConnector-ms",
		"a.theme", "a.themepack", "desktop.ini", "Desktop.INI",
	} {
		if !isDangerous(n) {
			t.Errorf("%s not flagged", n)
		}
	}
	for _, n := range []string{"desktop.ini", "x.url", "x.LNK", "x.scf"} {
		if !isExplorerParsed(n) {
			t.Errorf("%s not treated as parsed by Explorer", n)
		}
	}
	for _, n := range []string{"film.mkv", "notes.txt", "x.ini", "mydesktop.ini"} {
		if isExplorerParsed(n) {
			t.Errorf("%s treated as parsed by Explorer", n)
		}
	}
}

// The same check through a real client: metadata set on a torrent added by infohash, as for a
// magnet, goes through validatingStorage before any file exists.
func TestClientUsesValidatingStorage(t *testing.T) {
	root := t.TempDir()
	rejected := make(chan metainfo.Hash, 1)
	s := validatingStorage{
		ClientImplCloser: storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   root,
			FilePathMaker:   func(o storage.FilePathMakerOpts) string { return safeRelPath(o.Info, o.File) },
			PieceCompletion: storage.NewMapPieceCompletion(),
			Logger:          slog.New(slog.DiscardHandler),
		}),
		root:     root,
		onReject: func(ih metainfo.Hash, _ error) { rejected <- ih },
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = root
	cfg.DefaultStorage = s
	cfg.Slogger = slog.New(slog.DiscardHandler)
	cfg.NoDHT, cfg.DisableTCP, cfg.DisableUTP, cfg.DisableTrackers = true, true, true, true
	cfg.DisableIPv6, cfg.NoDefaultPortForwarding, cfg.DisableWebtorrent = true, true, true
	cfg.ListenPort = 0
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	defer s.Close()

	in := zeroLengthInfo()
	writeFile(t, filepath.Join(root, "t", "empty.txt"), "user data")
	b, err := bencode.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	ih := metainfo.HashBytes(b)
	tor, _ := cl.AddTorrentInfoHash(ih)
	if err := tor.SetInfoBytes(b); err == nil {
		t.Fatal("client opened storage for a refused torrent")
	}
	select {
	case got := <-rejected:
		if got != ih {
			t.Errorf("rejected %v, want %v", got, ih)
		}
	default:
		t.Error("onReject not called")
	}
	if c, _ := os.ReadFile(filepath.Join(root, "t", "empty.txt")); string(c) != "user data" {
		t.Errorf("existing file changed: %q", c)
	}
}

func FuzzSafeRelPath(f *testing.F) {
	f.Add("movie", "dir", "file.mkv", "")
	f.Add("..", "..", "evil.dll", "x")
	f.Add("", "C:", "Windows", "x")
	f.Add(`\\server\share`, "/", "etc", "passwd")
	f.Add("CON", "NUL", "a:b", "..")
	f.Add("a‮b", "\x00", "\xff", strings.Repeat("z", 300))
	f.Fuzz(func(t *testing.T, name, p1, p2, p3 string) {
		in := &metainfo.Info{Name: name, PieceLength: 1 << 18, Pieces: make([]byte, 20)}
		in.Files = []metainfo.FileInfo{{Path: []string{p1, p2, p3}, Length: 1}, {Path: []string{p1}, Length: 1}}
		root := t.TempDir()
		for i := range in.Files {
			rel := safeRelPath(in, &in.Files[i])
			if rel == "" || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
				t.Fatalf("%q %q -> not relative: %q", name, in.Files[i].Path, rel)
			}
			for _, part := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
				if part == ".." || part == "." {
					t.Fatalf("%q %q -> %q has a %q component", name, in.Files[i].Path, rel, part)
				}
			}
			if !isInside(root, filepath.Join(root, rel)) {
				t.Fatalf("%q %q -> %q escapes the root", name, in.Files[i].Path, rel)
			}
		}
	})
}

func TestCheckDownloadRootSystemFoldersAndLinks(t *testing.T) {
	if sys := os.Getenv("SystemRoot"); sys != "" {
		for _, p := range []string{sys, filepath.Join(sys, "System32")} {
			if _, err := checkDownloadRoot(p); err == nil {
				t.Errorf("%q accepted", p)
			}
		}
	}
	for _, p := range []string{`C:`, `\rooted`, `.`, `..\x`, `\\?\UNC\server\share`, `\\localhost\c$\x`} {
		if _, err := checkDownloadRoot(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	dir := t.TempDir()
	got, err := checkDownloadRoot(filepath.Join(dir, "a", "..", "b"))
	if err != nil || got != filepath.Join(dir, "b") {
		t.Errorf("checkDownloadRoot = %q, %v; want the cleaned path", got, err)
	}
}

func TestCheckDownloadRootRejectsJunction(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	link := filepath.Join(base, "link")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v %s", err, out)
	}
	if _, err := checkDownloadRoot(link); err == nil {
		t.Error("junction accepted as download root")
	}
}

func TestCheckNoReparsePointsJunction(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "plain"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkNoReparsePoints(root, filepath.Join(root, "plain", "new", "f.bin")); err != nil {
		t.Errorf("ordinary path rejected: %v", err)
	}
	link := filepath.Join(root, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v %s", err, out)
	}
	if err := checkNoReparsePoints(root, filepath.Join(root, "link", "f.bin")); err == nil {
		t.Error("junction inside the root accepted")
	}
	if err := checkNoReparsePoints(root, filepath.Join(root, "plain", "f.bin")); err != nil {
		t.Errorf("sibling of the junction rejected: %v", err)
	}
}

func TestIsExplorerParsed(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"a.url", true}, {"A.LNK", true}, {"x.scf", true}, {"x.library-ms", true},
		{"x.searchconnector-ms", true}, {"x.theme", true}, {"x.themepack", true},
		{"desktop.ini", true}, {"Desktop.INI", true}, {"sub desktop.ini", false},
		{"movie.mkv", false}, {"", false}, {"lnk", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isExplorerParsed(tt.name); got != tt.want {
				t.Errorf("isExplorerParsed(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestMediaKind(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"a.mp4", "inline"}, {"A.MP3", "inline"}, {"x.flac", "inline"}, {"x.webm", "inline"},
		{"x.mkv", "external"}, {"x.AVI", "external"}, {"x.ts", "external"}, {"x.wma", "external"},
		{"x.txt", ""}, {"mp4", ""}, {"", ""}, {"x.mp4.exe", ""}, {".mp4", "inline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mediaKind(tt.name); got != tt.want {
				t.Errorf("mediaKind(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

// The storage trusts a file of the right size without hashing it: a torrent added for the first
// time must not find any of its files there, and is refused before anything is touched.
func TestFreshTorrentRefusesExistingFiles(t *testing.T) {
	ih := metainfo.Hash{1}
	tests := []struct {
		name, file, content string
		fresh, wantErr      bool
	}{
		{"same size", "a.txt", "x", true, true},
		{"another size", "a.txt", "longer", true, true},
		{"unfinished download", "a.txt.part", "x", true, false},
		{"unrelated file in its folder", "b.txt", "x", true, true},
		{"known torrent", "a.txt", "x", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			p := filepath.Join(root, "t", tt.file)
			writeFile(t, p, tt.content)
			var fresh sync.Map
			if tt.fresh {
				fresh.Store(ih.HexString(), true)
			}
			rejected := 0
			s := validatingStorage{
				ClientImplCloser: storage.NewFileOpts(storage.NewFileClientOpts{
					ClientBaseDir: root, FilePathMaker: pathMaker(), PieceCompletion: storage.NewMapPieceCompletion(),
					Logger: slog.New(slog.DiscardHandler),
				}),
				root: root, fresh: &fresh, onReject: func(metainfo.Hash, error) { rejected++ },
			}
			defer s.Close()
			ts, err := s.OpenTorrent(context.Background(), info("t", []string{"a.txt"}), ih)
			if (err != nil) != tt.wantErr || (rejected == 1) != tt.wantErr {
				t.Fatalf("OpenTorrent = %v, rejected %d", err, rejected)
			}
			if err == nil {
				ts.Close()
				if _, still := fresh.Load(ih.HexString()); still {
					t.Error("still fresh after opening")
				}
			}
			if b, _ := os.ReadFile(p); string(b) != tt.content {
				t.Errorf("existing file changed to %q", b)
			}
		})
	}
}

// Whatever makes the storage refuse a torrent, the engine must hear of it: the library would ask
// peers for the same metadata forever.
func TestStorageRefusalIsReported(t *testing.T) {
	root := t.TempDir()
	rejected := 0
	s := validatingStorage{
		ClientImplCloser: storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir: root, FilePathMaker: func(storage.FilePathMakerOpts) string { return `..\outside` },
			PieceCompletion: storage.NewMapPieceCompletion(), Logger: slog.New(slog.DiscardHandler),
		}),
		root: root, onReject: func(metainfo.Hash, error) { rejected++ },
	}
	defer s.Close()
	if _, err := s.OpenTorrent(context.Background(), info("t", []string{"a.txt"}), metainfo.Hash{1}); err == nil {
		t.Fatal("the library accepted a path outside its folder")
	}
	if rejected != 1 {
		t.Errorf("onReject called %d times", rejected)
	}
}

func TestValidateInfoPartAndPadding(t *testing.T) {
	root := t.TempDir()
	for _, files := range [][][]string{{{"x"}, {"X.part"}}, {{"X.part"}, {"x"}}, {{"x", "a"}, {"x.part"}, {"x"}}, {{"x"}, {"X.PART", "a"}}} {
		if err := validateInfo(info("t", files...), root); err == nil {
			t.Errorf("%v accepted: one file would overwrite the other", files)
		}
	}
	in := info("t", []string{"a"}, []string{".pad", "100"}, []string{"b"}, []string{".pad", "100"})
	in.Files[1].Attr, in.Files[3].Attr = "p", "p"
	if err := validateInfo(in, root); err != nil {
		t.Errorf("repeated padding refused: %v", err)
	}
}

func TestShellTricksAreDefused(t *testing.T) {
	const clsid = "{ED7BA470-8E54-465E-825C-99712043E01C}"
	tests := []struct{ in, want string }{
		{"Holiday." + clsid, "Holiday._" + clsid[1:]},
		{clsid, clsid}, // without an extension it is an ordinary name
		{"a {b}", "a {b}"},
	}
	for _, tt := range tests {
		if got := sanitizeComponent(tt.in); got != tt.want {
			t.Errorf("sanitizeComponent(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	in := info("t", []string{"Desktop.ini"}, []string{"film.mkv"})
	if rel := safeRelPath(in, &in.Files[0]); rel != `t\Desktop.ini.blocked` || !isExplorerParsed(filepath.Base(rel)) || !isDangerous(filepath.Base(rel)) {
		t.Errorf("Explorer would read %q", rel)
	}
	if rel := safeRelPath(in, &in.Files[1]); rel != `t\film.mkv` {
		t.Errorf("ordinary file renamed to %q", rel)
	}
}

// VLC opens a playlist whatever its name is, and contacts the servers in it outside the VPN.
func TestCheckMedia(t *testing.T) {
	ts := make([]byte, 400)
	ts[0], ts[188] = 0x47, 0x47
	m2ts := make([]byte, 400)
	m2ts[4], m2ts[196] = 0x47, 0x47
	id3 := func(rest string) string {
		return "ID3\x04\x00\x00\x00\x00\x01\x00" + strings.Repeat("\x00", 128) + rest
	}
	tests := []struct {
		name, content string
		ok            bool
	}{
		{"mkv", "\x1a\x45\xdf\xa3 matroska data", true},
		{"mp4", "\x00\x00\x00\x10ftypisom\x00\x00\x00\x00\x00\x00\x00\x08moov", true},
		{"avi", "RIFF\x00\x00\x00\x00AVI LIST", true},
		{"wav", "RIFF\x00\x00\x00\x00WAVEfmt ", true},
		{"wmv", "\x30\x26\xb2\x75\x8e\x66\xcf\x11\xa6\xd9", true},
		{"vob", "\x00\x00\x01\xba\x44\x00", true},
		{"ts", string(ts), true},
		{"m2ts", string(m2ts), true},
		{"mp3", "\xff\xfb\x90\x64 frame data", true},
		{"mp3 with tag", id3("\xff\xfb\x90\x64 frame data"), true},
		{"flac", "fLaC\x00\x00\x00\x22", true},
		{"m3u", "#EXTM3U\nhttp://example.com/a", false},
		{"m3u with BOM", "\xef\xbb\xbf#EXTM3U\nhttp://example.com/a", false},
		{"UTF-16 text", "\xff\xfeh\x00t\x00t\x00p\x00", false},
		{"bare address", "http://example.com/a", false},
		{"pls", "[playlist]\nFile1=http://example.com/a", false},
		{"playlist behind a tag", id3("#EXTM3U\nhttp://example.com/a"), false},
		{"other RIFF", "RIFF\x00\x00\x00\x00RMP3data", false},
		{"one sync byte", "Ghttp://example.com/a", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkMedia(strings.NewReader(tt.content)); (err == nil) != tt.ok {
				t.Errorf("checkMedia = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

// Windows gives long names short aliases such as "UBUNTU~1.04D": as a torrent name it would be a
// second way into another torrent's folder. The name itself stays: files saved under it are found.
func TestShortNameOfAnExistingFolder(t *testing.T) {
	root, in := t.TempDir(), info("UBUNTU~1.04D", []string{"a.txt"})
	if got := torrentDirName(in); got != "UBUNTU~1.04D" {
		t.Errorf("renamed to %q", got)
	}
	if err := checkNothingThere(in, root); err != nil {
		t.Errorf("nothing there, but: %v", err)
	}
	writeFile(t, filepath.Join(root, "UBUNTU~1.04D", "a.txt.part"), "x")
	if err := checkNothingThere(in, root); err == nil {
		t.Error("shares the folder of another torrent")
	}
}

func TestNewTorrentNeedsItsOwnFolder(t *testing.T) {
	tests := []struct {
		name   string
		there  []string
		wantOK bool
	}{
		{"no folder", nil, true},
		{"unfinished files of the same torrent", []string{`t\a.txt.part`, `t\sub\B.txt.part`}, true},
		{"a file of somebody else", []string{`t\setup.exe`}, false},
		{"a file of somebody else, deeper", []string{`t\sub\setup.exe`}, false},
		{"another folder is not a concern", []string{`other\setup.exe`}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for _, p := range tt.there {
				writeFile(t, filepath.Join(root, p), "x")
			}
			err := checkNothingThere(info("t", []string{"a.txt"}, []string{"sub", "b.txt"}), root)
			if (err == nil) != tt.wantOK {
				t.Errorf("%v", err)
			}
		})
	}
}

// A torrent could plant a DLL, or portable-mode settings, next to the program.
func TestDownloadRootIsNotTheProgramFolder(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkDownloadRoot(filepath.Dir(exe)); err == nil {
		t.Error("the program's own folder was accepted")
	}
	if _, err := checkDownloadRoot(filepath.Join(filepath.Dir(exe), "Downloads")); err != nil {
		t.Errorf("a folder next to the program, as in portable mode: %v", err)
	}
}

func TestCheckMediaMP4(t *testing.T) {
	box := func(kind string, body ...string) string {
		b := strings.Join(body, "")
		return string(binary.BigEndian.AppendUint32(nil, uint32(8+len(b)))) + kind + b
	}
	big := func(kind, b string) string {
		return "\x00\x00\x00\x01" + kind + string(binary.BigEndian.AppendUint64(nil, uint64(16+len(b)))) + b
	}
	ftyp, mvhd := box("ftyp", "isom\x00\x00\x02\x00"), box("mvhd", strings.Repeat("\x00", 100))
	tests := []struct {
		name, content string
		wantOK        bool
	}{
		{"index first", ftyp + box("moov", mvhd) + box("mdat", "x"), true},
		{"index last", ftyp + box("mdat", strings.Repeat("x", 500)) + box("moov", mvhd), true},
		{"64-bit data size", ftyp + big("mdat", "xxxx") + box("moov", mvhd), true},
		{"reference movie", ftyp + box("moov", box("rmra", box("rmda", box("rdrf", "url http://192.0.2.1/x")))), false},
		{"reference movie at the end", ftyp + box("mdat", "x") + box("moov", mvhd, box("rmra")), false},
		{"reference movie behind a size that looks like MPEG", "\x00\x00\x01\xb8udta" + strings.Repeat("\x00", 0x1b0) + box("moov", box("rmra")), false},
		{"reference movie under the fallback name", box("foov", box("rmra")), false},
		{"fallback name before the index", box("foov", mvhd) + box("moov", box("rmra")), false},
		{"starts with user data", box("udta", "x") + box("moov", mvhd), true},
		{"other bytes after the index", ftyp + box("moov", mvhd) + box("mdat", "x") + "\xff\xff\xff\xffjunkjunk", true},
		{"many fragments", ftyp + box("moov", mvhd) + strings.Repeat(box("moof", "x")+box("mdat", "x"), 6000), true},
		{"compressed index", ftyp + box("moov", box("cmov", "x")), false},
		{"no index", ftyp + box("mdat", "x"), false},
		{"size beyond the end", ftyp + "\x00\xff\xff\xffmoov", false},
		{"size smaller than its header", ftyp + "\x00\x00\x00\x04moov", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkMedia(strings.NewReader(tt.content)); (err == nil) != tt.wantOK {
				t.Errorf("%v", err)
			}
		})
	}
}

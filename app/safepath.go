package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/sys/windows"
	"golang.org/x/text/unicode/norm"
)

// Limits applied to every torrent once its metadata is known (protection against "torrent bombs").
const (
	maxFiles        = 10000
	maxDepth        = 32
	maxPathLen      = 4096
	minPieceLength  = 16 << 10
	maxPieceLength  = 256 << 20 // BEP 3 does not require a power of two; maxPieces bounds the rest
	maxPieces       = 600000
	maxComponentLen = 180
)

var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true,
}

func init() {
	for _, p := range []string{"COM", "LPT"} {
		for _, d := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³"} {
			reservedNames[p+d] = true
		}
	}
}

// isInvisibleOrBidi reports characters that can disguise a file name, such as the
// right-to-left override used to make "x‮gpj.exe" display as "xexe.jpg".
func isInvisibleOrBidi(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	case r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF, r == 0x00AD:
		return true
	}
	return false
}

// sanitizeComponent turns one untrusted path element into a safe Windows file name.
// It never returns "", ".", "..", a reserved device name, or a name containing a separator.
func sanitizeComponent(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "_")
	}
	s = norm.NFC.String(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteRune('_')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteRune('_')
		case isInvisibleOrBidi(r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := defuseCLSID(fitComponent(b.String()))
	if isReservedName(out) {
		out = fitComponent("_" + out)
	}
	return out
}

// defuseCLSID breaks a name ending in ".{class id}": Explorer shows such a folder as the shell
// object with that id, for example the Control Panel, and hides what is really inside.
func defuseCLSID(s string) string {
	if i := len(s) - 38; i > 0 && s[i-1] == '.' && s[i] == '{' && s[len(s)-1] == '}' {
		return s[:i] + "_" + s[i+1:]
	}
	return s
}

// fitComponent trims what Windows would strip and truncates to maxComponentLen. Trailing dots and
// spaces are removed again after truncating: Windows strips them silently, so "x.exe." would land
// on disk as "x.exe" while isDangerous only sees the extension ".".
func fitComponent(s string) string {
	out := trimComponent(s)
	if len(out) > maxComponentLen {
		ext := filepath.Ext(out)
		if len(ext) > 16 || !utf8.ValidString(ext) {
			ext = ""
		}
		cut := maxComponentLen - len(ext)
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = trimComponent(out[:cut] + ext)
	}
	return out
}

func trimComponent(s string) string {
	// Windows silently strips trailing dots and spaces, which would let two names collide.
	s = strings.TrimRight(strings.TrimLeft(s, " "), ". ")
	if s == "" {
		return "_"
	}
	return s
}

// isReservedName reports DOS device names, which Windows matches before the first dot and
// ignoring trailing spaces ("CON .txt", "com1.log").
func isReservedName(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	return reservedNames[strings.ToUpper(strings.TrimRight(base, " "))]
}

// safeRelPath is the storage.FilePathMaker: it maps a torrent file to a path relative to the
// download directory that can never leave it.
func safeRelPath(info *metainfo.Info, fi *metainfo.FileInfo) string {
	return safeRelPathIn(torrentDirName(info), fi)
}

// safeRelPathIn is safeRelPath with the torrent's folder already known: for a v2 torrent finding
// it walks the whole file tree, far too slow to repeat for each of thousands of files.
func safeRelPathIn(dir string, fi *metainfo.FileInfo) string {
	parts := []string{dir}
	for _, p := range fi.BestPath() {
		parts = append(parts, sanitizeComponent(p))
	}
	rel := filepath.Join(parts...)
	if isExplorerParsed(filepath.Base(rel)) {
		rel += inertSuffix
	}
	return rel
}

// inertSuffix is added on disk to the files Explorer reads by itself. Leaving them deselected is
// not enough: a piece shared with a wanted file brings them along.
const inertSuffix = ".blocked"

// pathMaker returns a storage.FilePathMaker that finds each torrent's folder once.
func pathMaker() func(storage.FilePathMakerOpts) string {
	var mu sync.Mutex
	var last *metainfo.Info
	var dir string
	return func(o storage.FilePathMakerOpts) string {
		mu.Lock()
		defer mu.Unlock()
		if o.Info != last {
			last, dir = o.Info, torrentDirName(o.Info)
		}
		return safeRelPathIn(dir, o.File)
	}
}

// isPadding reports BEP 47 padding: zeros that align the next file, never stored on disk.
func isPadding(fi *metainfo.FileInfo) bool { return strings.Contains(fi.Attr, "p") }

// torrentDirName is the per-torrent folder (or, for a single-file torrent, the file name). Every
// torrent gets one: a nameless torrent would otherwise spill its files straight into the download
// directory, next to other torrents' files.
func torrentDirName(info *metainfo.Info) string {
	name := info.BestName()
	if s := sanitizeComponent(name); name != "" && name != metainfo.NoName && s != "_" {
		return s
	}
	// The piece hashes identify the content, so two nameless torrents never share a folder.
	if len(info.Pieces) >= 6 {
		return "unnamed_" + hex.EncodeToString(info.Pieces[:6])
	}
	return "unnamed"
}

// validateInfo checks the torrent's metadata against the limits and the target directory before
// any byte is written. It rejects torrents whose sanitized paths would collide.
func validateInfo(info *metainfo.Info, root string) error {
	files := info.UpvertedFiles()
	if len(files) > maxFiles {
		return fmt.Errorf("too many files (%d, maximum %d)", len(files), maxFiles)
	}
	if info.PieceLength < minPieceLength {
		return fmt.Errorf("pieces too small (%d bytes)", info.PieceLength)
	}
	if info.PieceLength > maxPieceLength {
		return fmt.Errorf("pieces too large (%d bytes)", info.PieceLength)
	}
	if info.Length < 0 {
		return errors.New("negative torrent length")
	}
	if n := info.NumPieces(); n > maxPieces {
		return fmt.Errorf("too many pieces (%d, maximum %d)", n, maxPieces)
	}
	seenFiles := make(map[string]bool, len(files))
	seenDirs := make(map[string]bool)
	checked := make(map[string]bool) // folders already searched for links
	dir := torrentDirName(info)
	var total int64
	for i := range files {
		fi := &files[i]
		if fi.Length < 0 {
			return errors.New("a file has a negative length")
		}
		if fi.Length > math.MaxInt64-total {
			return errors.New("invalid total torrent size")
		}
		total += fi.Length
		if len(fi.BestPath()) > maxDepth {
			return errors.New("folders nested too deeply")
		}
		if isPadding(fi) {
			continue
		}
		rel := safeRelPathIn(dir, fi)
		full := filepath.Join(root, rel)
		if len(full) > maxPathLen {
			return errors.New("file path too long")
		}
		if !isInside(root, full) {
			return errors.New("path outside the download folder")
		}
		key := strings.ToLower(rel)
		part := key + ".part" // where the storage keeps the file until it is complete
		if seenFiles[key] || seenDirs[key] || seenFiles[part] || seenDirs[part] {
			return fmt.Errorf("two files with the same name: %s", rel)
		}
		seenFiles[key], seenFiles[part] = true, true
		for d := filepath.Dir(key); d != "." && d != string(filepath.Separator); d = filepath.Dir(d) {
			if seenFiles[d] {
				return fmt.Errorf("a file and a folder with the same name: %s", d)
			}
			seenDirs[d] = true
		}
		if err := checkNewReparsePoints(root, full, checked); err != nil {
			return err
		}
		if fi.Length == 0 {
			if err := checkZeroLengthTarget(full); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkZeroLengthTarget refuses an empty torrent file whose path already holds data: the storage
// creates empty files as soon as it opens, without .part, so the existing file would become part
// of the torrent (and older versions of the library truncated it).
func checkZeroLengthTarget(full string) error {
	fi, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check %s: %w", full, err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > 0 {
		return fmt.Errorf("a non-empty file with the same name already exists: %s", full)
	}
	return nil
}

// validatingStorage runs validateInfo before the file storage creates anything on disk. For a
// magnet the metadata arrives from peers and the storage opens at once, before whenInfo could
// check it. On failure the library discards the metadata and would fetch it again forever, so
// onReject is told to drop the torrent; it is called with the client lock held and must not block.
type validatingStorage struct {
	storage.ClientImplCloser
	root     string
	onReject func(metainfo.Hash, error)
	// fresh holds the torrents that have not opened yet: their files must not exist.
	fresh *sync.Map
}

func (s validatingStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	t, err := s.open(ctx, info, ih)
	if err != nil && s.onReject != nil {
		s.onReject(ih, err)
	}
	return t, err
}

func (s validatingStorage) open(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	if err := validateInfo(info, s.root); err != nil {
		return storage.TorrentImpl{}, err
	}
	if s.fresh != nil {
		if _, ok := s.fresh.Load(ih.HexString()); ok {
			if err := checkNothingThere(info, s.root); err != nil {
				return storage.TorrentImpl{}, err
			}
		}
	}
	t, err := s.ClientImplCloser.OpenTorrent(ctx, info, ih)
	if err == nil && s.fresh != nil {
		s.fresh.Delete(ih.HexString()) // from here on the files are the torrent's own
	}
	return t, err
}

// checkNothingThere refuses a torrent added for the first time when one of its files already exists.
// The storage takes a file of the right size as complete without hashing it, and would send a
// document of the user's to anyone who guessed its name and size; a file of another size would be
// overwritten. Unfinished .part files are fine: their pieces are hashed before use.
func checkNothingThere(info *metainfo.Info, root string) error {
	files := info.UpvertedFiles()
	dir := torrentDirName(info)
	for i := range files {
		if isPadding(&files[i]) {
			continue
		}
		full := filepath.Join(root, safeRelPathIn(dir, &files[i]))
		fi, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot check %s: %w", full, err)
		}
		if files[i].Length == 0 && fi.Mode().IsRegular() && fi.Size() == 0 {
			continue
		}
		return fmt.Errorf("%s already exists, and Locksalot does not touch files it did not download: move or rename it, or choose another download folder, then add the torrent again", full)
	}
	return checkFolderIsOwn(info, dir, root)
}

// shortName matches the aliases Windows gives to long names, such as "UBUNTU~1.ISO".
var shortName = regexp.MustCompile(`^[^.]{1,6}~[0-9]{1,6}(\.[^.]{1,3})?$`)

// checkFolderIsOwn refuses a new torrent whose folder already holds something else. It would add
// its files next to the user's or to another torrent's, for example a DLL beside an installer.
// What an earlier download of the same torrent left there is fine.
func checkFolderIsOwn(info *metainfo.Info, dir, root string) error {
	if !info.IsDir() {
		return nil
	}
	own := map[string]bool{}
	files := info.UpvertedFiles()
	for i := range files {
		if isPadding(&files[i]) {
			continue
		}
		rel := strings.ToLower(safeRelPathIn(dir, &files[i]))
		own[rel], own[rel+".part"] = true, true
		for d := filepath.Dir(rel); d != "." && !own[d]; d = filepath.Dir(d) {
			own[d] = true
		}
	}
	top := filepath.Join(root, dir)
	inUse := fmt.Errorf("the folder %s already exists and holds other files: move or rename it, or choose another download folder, then add the torrent again", top)
	if shortName.MatchString(dir) {
		// Under this name it could be the folder of another torrent, unfinished files included.
		if _, err := os.Lstat(top); !errors.Is(err, fs.ErrNotExist) {
			return inUse
		}
	}
	return filepath.WalkDir(top, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			if p == top && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("cannot check %s: %w", p, err)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if !own[strings.ToLower(rel)] {
			return inUse
		}
		return nil
	})
}

func isInside(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// checkNoReparsePoints refuses paths where an existing element below root is a junction or
// symbolic link, which could redirect writes outside the download directory.
func checkNoReparsePoints(root, full string) error {
	return checkNewReparsePoints(root, full, map[string]bool{})
}

// checkNewReparsePoints skips the paths already in checked, and adds those it finds clean.
func checkNewReparsePoints(root, full string, checked map[string]bool) error {
	rel, err := filepath.Rel(root, full)
	if err != nil {
		return err
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if checked[cur] {
			continue
		}
		for _, candidate := range []string{cur, cur + ".part"} {
			attrs, err := getFileAttributes(candidate)
			if err != nil {
				continue // does not exist yet
			}
			if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				return fmt.Errorf("the folder contains a link (junction or symlink): %s", candidate)
			}
		}
		checked[cur] = true
	}
	return nil
}

func getFileAttributes(p string) (uint32, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return 0, err
	}
	a, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return 0, err
	}
	return a, nil
}

// checkDownloadRoot rejects download folders that are links themselves or live in system folders.
func checkDownloadRoot(root string) (string, error) {
	if root == "" || !filepath.IsAbs(root) {
		return "", errors.New("the download folder must be a full path")
	}
	root = filepath.Clean(root)
	// Only a local drive letter: UNC shares and \\?\ or \\.\ device paths bypass the checks
	// below, and a share would receive the user's Windows credentials.
	if vol := filepath.VolumeName(root); len(vol) != 2 || vol[1] != ':' {
		return "", errors.New("the download folder must be on a drive with a letter, for example D:\\")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("cannot create the download folder: %w", err)
	}
	if a, err := getFileAttributes(root); err == nil && a&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", errors.New("the download folder cannot be a link (junction or symlink)")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	for _, env := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
		if sys := os.Getenv(env); sys != "" && isInside(filepath.Clean(sys), real) {
			return "", errors.New("do not use a system folder for downloads")
		}
	}
	// A torrent could put a DLL, or the Data folder of portable mode with settings of its own, next
	// to the program: at the next start the kill switch would be off.
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil && strings.EqualFold(filepath.Dir(exe), real) {
			return "", errors.New("the download folder cannot be the one Locksalot.exe is in: choose another folder, or move the program")
		}
	}
	return root, nil
}

// Extensions Windows can execute or that open with elevated trust. Classification uses the real,
// sanitized extension, so a right-to-left override cannot disguise it.
var dangerousExt = map[string]bool{
	".exe": true, ".com": true, ".scr": true, ".bat": true, ".cmd": true, ".pif": true, ".cpl": true,
	".msi": true, ".msp": true, ".msix": true, ".appx": true, ".appxbundle": true, ".ps1": true,
	".psm1": true, ".vbs": true, ".vbe": true, ".js": true, ".jse": true, ".wsf": true, ".wsh": true,
	".hta": true, ".jar": true, ".lnk": true, ".url": true, ".reg": true, ".chm": true, ".dll": true,
	".sys": true, ".iso": true, ".img": true, ".vhd": true, ".vhdx": true, ".application": true,
	".gadget": true, ".scf": true, ".inf": true, ".settingcontent-ms": true, ".library-ms": true,
	".docm": true, ".xlsm": true, ".pptm": true, ".one": true, ".msc": true, ".xll": true,
	".appinstaller": true, ".appref-ms": true, ".diagcab": true, ".rdp": true, ".wsc": true,
	".htm": true, ".html": true, ".svg": true, ".mht": true, ".mhtml": true, ".xhtml": true, ".xht": true,
	".msu": true, ".mst": true, ".msixbundle": true, ".ps1xml": true, ".psd1": true, ".psc1": true,
	".ws": true, ".sct": true, ".vb": true, ".shb": true, ".shs": true, ".hlp": true, ".ocx": true, ".drv": true,
	".job": true, ".ade": true, ".adp": true, ".mde": true, ".accde": true, ".website": true, ".xbap": true,
	".dotm": true, ".xltm": true, ".xlam": true, ".xlsb": true, ".potm": true, ".ppsm": true, ".ppam": true, ".sldm": true,
	".slk": true, ".iqy": true, ".oqy": true, ".rqy": true, ".diagcfg": true, ".diagpkg": true, ".search-ms": true,
	".py": true, ".pyw": true, ".pyz": true, ".pyzw": true, ".jnlp": true, ".vhdm": true, ".wim": true,
	".ppkg": true, ".crt": true, ".osdx": true, ".vsix": true, ".sh": true, ".accdb": true,
}

// Files Explorer reads by itself when it shows the folder: they can point an icon at a remote
// share and leak the user's NTLM hash without a click. They start deselected.
var explorerParsedExt = map[string]bool{
	".url": true, ".lnk": true, ".scf": true, ".library-ms": true, ".searchconnector-ms": true,
	".theme": true, ".themepack": true, ".deskthemepack": true, ".search-ms": true, ".website": true,
}

func isExplorerParsed(name string) bool {
	name = strings.TrimSuffix(name, inertSuffix)
	return explorerParsedExt[strings.ToLower(filepath.Ext(name))] || strings.EqualFold(name, "desktop.ini")
}

func isDangerous(name string) bool {
	name = strings.TrimSuffix(name, inertSuffix)
	return dangerousExt[strings.ToLower(filepath.Ext(name))] || isExplorerParsed(name)
}

var inlineMediaExt = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg",
	".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	".wav": "audio/wav", ".flac": "audio/flac",
}

var externalMediaExt = map[string]bool{
	".mkv": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true, ".ts": true, ".m2ts": true,
	".mpg": true, ".mpeg": true, ".ogv": true, ".3gp": true, ".divx": true, ".vob": true,
	".aac": true, ".ac3": true, ".dts": true, ".wma": true, ".mka": true,
}

// isMediaStart reports whether b, the first bytes of a file, belongs to an audio or video format.
// VLC ignores names and looks at the content: a "film.mkv" holding a playlist, or just a web
// address, would make it contact that server by itself, outside the kill switch. The list says what
// is allowed, because a playlist needs no recognisable header.
func isMediaStart(b []byte) bool {
	at := func(off int, sigs ...string) bool {
		for _, s := range sigs {
			if len(b) >= off+len(s) && string(b[off:off+len(s)]) == s {
				return true
			}
		}
		return false
	}
	switch {
	case at(0, "\x1a\x45\xdf\xa3", "OggS", "fLaC", "FLV\x01", "ADIF", "\x0b\x77", "DTSHDHDR"), // MKV/WebM, Ogg, FLAC, FLV, AAC, AC-3, DTS-HD
		at(0, "\x7f\xfe\x80\x01", "\xfe\x7f\x01\x80", "\x1f\xff\xe8\x00", "\xff\x1f\x00\xe8"), // DTS
		at(0, "\x30\x26\xb2\x75\x8e\x66\xcf\x11"),                                             // ASF: WMV, WMA
		at(0, "RIFF", "RF64") && at(8, "AVI ", "AVIX", "WAVE"):
		return true
	case at(0, "\x00\x00\x01"): // MPEG program or elementary stream
		return len(b) > 3 && b[3] >= 0xb0
	case at(0, "\x47"): // MPEG transport stream: a sync byte in every packet
		return at(188, "\x47")
	case at(4, "\x47"): // the same with timestamps (M2TS)
		return at(196, "\x47")
	}
	// MPEG audio and AAC frames: 11 sync bits.
	return len(b) > 1 && b[0] == 0xff && b[1]&0xe0 == 0xe0 && b[1] != 0xff && b[1] != 0xfe
}

// checkMedia reads the start of r and refuses what is not audio or video. VLC skips ID3 tags
// before looking at the content, so they are skipped here too.
func checkMedia(r io.ReadSeeker) error {
	var off int64
	for range 4 {
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			return err
		}
		b := make([]byte, 256)
		n, err := io.ReadFull(r, b)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		b = b[:n]
		if n < 10 || string(b[:3]) != "ID3" {
			// First of all: the size of the first box can look like the start of another format.
			if n >= 8 && mp4Start[string(b[4:8])] {
				return checkMP4(r, off)
			}
			if isMediaStart(b) {
				return nil
			}
			break
		}
		size := int64(b[6]&0x7f)<<21 | int64(b[7]&0x7f)<<14 | int64(b[8]&0x7f)<<7 | int64(b[9]&0x7f)
		off += 10 + size
		if b[5]&0x10 != 0 {
			off += 10 // footer
		}
	}
	return errNotMedia
}

// mp4Start holds the boxes an MP4, MOV or 3GP file can begin with, for VLC too.
var mp4Start = map[string]bool{
	"ftyp": true, "moov": true, "foov": true, "moof": true, "mdat": true, "udta": true,
	"wide": true, "free": true, "skip": true, "uuid": true, "pnot": true,
}

var errStop = errors.New("stop")

// checkMP4 looks for the index of an MP4 or MOV file and refuses the kind that only points
// somewhere else: VLC follows a "reference movie" (rmra) to the server it names. A compressed index
// (cmov) could hide one. The search ends at the first moov, the one players use: what follows can be
// long, not downloaded yet, or not in order. A foov is what VLC falls back to without a moov.
func checkMP4(r io.ReadSeeker, start int64) error {
	end, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	found := false
	err = mp4Boxes(r, start, end, func(kind string, from, to int64) error {
		if kind != "moov" && kind != "foov" {
			return nil
		}
		found = true
		err := mp4Boxes(r, from, to, func(kind string, _, _ int64) error {
			if kind == "rmra" || kind == "cmov" {
				return errNotMedia
			}
			return nil
		})
		if err == nil && kind == "moov" {
			err = errStop
		}
		return err
	})
	if errors.Is(err, errStop) {
		return nil
	}
	if err == nil && !found {
		err = errNotMedia
	}
	return err
}

// mp4Boxes calls visit for each box between from and to. Sizes come from the file: every step goes
// forward, and the number of boxes is bounded.
func mp4Boxes(r io.ReadSeeker, from, to int64, visit func(kind string, from, to int64) error) error {
	for range 10000 {
		if to-from < 8 {
			return nil
		}
		if _, err := r.Seek(from, io.SeekStart); err != nil {
			return err
		}
		var h [16]byte
		if _, err := io.ReadFull(r, h[:8]); err != nil {
			return err
		}
		size, header := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		switch size {
		case 0: // up to the end
			size = to - from
		case 1: // 64-bit size
			if _, err := io.ReadFull(r, h[8:]); err != nil {
				return err
			}
			size, header = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		if size < header || size > to-from {
			return errNotMedia
		}
		if err := visit(string(h[4:8]), from+header, from+size); err != nil {
			return err
		}
		from += size
	}
	return errNotMedia
}

var errNotMedia = errors.New("this file does not contain audio or video, whatever its name says: it was not opened in VLC, because it could make VLC contact a server outside the VPN")

func mediaKind(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if _, ok := inlineMediaExt[ext]; ok {
		return "inline"
	}
	if externalMediaExt[ext] {
		return "external"
	}
	return ""
}

// displayName shows hidden characters instead of letting them reorder the text.
func displayName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if isInvisibleOrBidi(r) || r < 0x20 || r == 0x7f {
			fmt.Fprintf(&b, "[U+%04X]", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

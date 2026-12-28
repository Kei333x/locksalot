package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/iplist"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/mse"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

const (
	maxTorrentFileSize = 10 << 20
	maxMagnetLen       = 4096
	defaultMaxConns    = 50
)

// Engine owns the torrent client and every torrent the user added. The client can be stopped
// and restarted (settings change, VPN lost) while the list of torrents stays.
type Engine struct {
	st *store

	mu        sync.Mutex
	settings  Settings
	setup     bool // first start: nothing leaves until the settings are saved once
	netKey    string
	root      string
	cl        *torrent.Client
	stor      storage.ClientImplCloser
	pieces    storage.PieceCompletion
	plan      *netPlan
	state     string // running | stopped | setup | vpn-missing | error
	stateMsg  string
	items     map[string]*item
	order     []string
	pending   []pendingAdd
	views     []TorrentView
	downLimit *rate.Limiter
	upLimit   *rate.Limiter
	lastSave  time.Time
	lastTick  time.Time // when refreshLocked last measured the speeds

	warning string // non-blocking network advice shown in the UI

	// Problems with the saved files, shown with the warning. settingsNotice clears when the user
	// saves the settings; noPersist keeps an unreadable torrents.json from being overwritten.
	settingsNotice string
	recordsNotice  string
	noPersist      bool

	// V-18: after an unclean exit every saved torrent is re-hashed once, one at a time, before
	// it uploads or is reported complete. The running marker stays until all are verified.
	verifyNeeded map[string]bool

	// Torrents the storage has never opened, by infohash: see checkNothingThere. Read with the
	// client lock held, so not under mu.
	fresh    sync.Map
	verifyCh chan verifyJob
	markCh   chan markJob

	// The client is restarted automatically while the VPN is up but the last start failed.
	retryAt    time.Time
	retryDelay time.Duration

	publicIP    string
	publicIPAt  time.Time
	publicIPVia *netPlan // the answer only holds for the plan it was asked through

	// The parsed user blocklist, kept so that a restart does not parse it again under the lock.
	blocklistPath string
	blocklist     iplist.Ranger

	// Torrents whose data is being deleted in the background: adding one again would race the
	// deletion against the files the new download writes.
	deleting map[string]bool

	// Set by Close: nothing may start the client again, not even a request already in flight.
	closed bool
}

var errClosing = errors.New("Locksalot is closing")

type item struct {
	rec       record
	mi        []byte // metainfo kept in memory (incognito, or before it is saved)
	t         *torrent.Torrent
	ready     bool // metadata validated and selection applied
	err       string
	baseUp    int64
	baseDown  int64
	lastUp    int64
	lastDown  int64
	speedUp   float64
	speedDn   float64
	marked    map[int]bool // files that received the Mark of the Web, or are queued for it
	markFails map[int]int
	files     []fileMeta // computed once the metadata is known
	lastFiles []FileView // as last seen with the client running
	seedDone  bool
	verifying bool // waiting for, or running, the post-crash data check
	incognito bool // added in incognito: never saved, and forgotten when incognito ends
}

type verifyJob struct {
	it *item
	t  *torrent.Torrent
}

// fileMeta is what the views need to know about a file and never changes.
type fileMeta struct {
	rel, path, media string
	dangerous        bool
}

type markJob struct {
	it   *item
	file int
	path string
}

// maxMarkTries bounds the attempts on a file that cannot take the mark: a missing file, or a disk
// without named streams (exFAT). One attempt a second leaves an antivirus time to let go.
const maxMarkTries = 60

type pendingAdd struct {
	ID     string `json:"id"`
	Magnet string `json:"-"`
	Name   string `json:"name"`
	Hash   string `json:"hash"`
}

type FileView struct {
	Index     int    `json:"index"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Done      int64  `json:"done"`
	Selected  bool   `json:"selected"`
	Dangerous bool   `json:"dangerous"`
	Media     string `json:"media"`
	Complete  bool   `json:"complete"`
	Stream    string `json:"stream,omitempty"`
}

type TorrentView struct {
	InfoHash string     `json:"infoHash"`
	Name     string     `json:"name"`
	HasInfo  bool       `json:"hasInfo"`
	Size     int64      `json:"size"`
	Done     int64      `json:"done"`
	Down     float64    `json:"down"`
	Up       float64    `json:"up"`
	Peers    int        `json:"peers"`
	Seeds    int        `json:"seeds"`
	State    string     `json:"state"`
	Error    string     `json:"error,omitempty"`
	Ratio    float64    `json:"ratio"`
	ETA      int64      `json:"eta"`
	Files    []FileView `json:"files"`
	// FileCount is set by Snapshot, which leaves out the files of the torrents not asked for.
	FileCount int `json:"fileCount"`
}

func newEngine(st *store) *Engine {
	s, serr := st.loadSettings()
	e := &Engine{
		st:        st,
		settings:  s,
		items:     map[string]*item{},
		downLimit: rate.NewLimiter(rate.Inf, 0),
		upLimit:   rate.NewLimiter(rate.Inf, 0),
		state:     "stopped",

		verifyNeeded: map[string]bool{},
		verifyCh:     make(chan verifyJob, 4096),
		markCh:       make(chan markJob, 1024),
	}
	if serr != nil {
		e.settingsNotice = "Settings could not be read (" + serr.Error() + "): to be safe, downloads run only through the VPN. Check the settings and save them."
	}
	setLanguage(s.Language)
	// Nothing saved yet: the user has not chosen how to connect.
	e.setup = serr == nil && (s.Unconfirmed || !exists(st.settingsPath()))
	e.applyLimits()
	// Empty after a crash. A clean exit leaves the torrents still to be checked, if any (R13).
	left, err := os.ReadFile(st.runningMarker())
	unclean := err == nil
	_ = os.WriteFile(st.runningMarker(), nil, 0o600)
	go e.verifyWorker()
	go e.markWorker()
	if !s.Incognito {
		recs, rerr := st.loadRecords()
		if rerr != nil {
			var ce *errCorrupt
			if errors.As(rerr, &ce) && ce.moved != "" {
				e.recordsNotice = "Torrent list could not be read: " + rerr.Error() + ". The list starts empty."
			} else {
				// Not moved aside: saving now would replace it, so nothing is saved until restart.
				e.noPersist = true
				e.recordsNotice = "Torrent list could not be read (" + rerr.Error() + "): changes made in this session will not be saved."
			}
		}
		for _, r := range recs {
			if !validHash(r.InfoHash) {
				continue
			}
			e.items[r.InfoHash] = &item{rec: r, baseUp: r.Uploaded, baseDown: r.Downloaded, marked: map[int]bool{}}
			e.order = append(e.order, r.InfoHash)
			if r.Fresh {
				e.fresh.Store(r.InfoHash, true)
				continue // nothing on disk to check
			}
			if _, err := os.Stat(st.torrentFile(r.InfoHash)); err != nil && r.Magnet != "" {
				continue // no metadata yet: the same
			}
			if unclean && (len(left) == 0 || strings.Contains(string(left), r.InfoHash)) {
				e.verifyNeeded[r.InfoHash] = true
			}
		}
	}
	return e
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return !errors.Is(err, fs.ErrNotExist)
}

func (e *Engine) Start() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startLocked()
	go e.loop()
}

func (e *Engine) applyLimits() {
	set := func(l *rate.Limiter, kbps int) {
		if kbps <= 0 {
			// The library refuses new connections while the download limiter has no tokens. A
			// rate.Inf limiter never accumulates tokens, so "unlimited" is a huge finite rate.
			l.SetBurst(math.MaxInt32)
			l.SetLimit(rate.Limit(1 << 40))
			return
		}
		bps := kbps * 1024
		l.SetLimit(rate.Limit(bps))
		l.SetBurst(max(bps, 256<<10))
	}
	set(e.downLimit, e.settings.DownKBps)
	set(e.upLimit, e.settings.UpKBps)
}

func (e *Engine) setState(state, msg string) {
	e.state, e.stateMsg = state, msg
}

// startLocked starts the client. It fails closed: without the chosen VPN adapter nothing starts.
func (e *Engine) startLocked() {
	if e.cl != nil || e.closed {
		return
	}
	s := e.settings
	e.netKey = s.networkKey()
	if e.setup {
		// Joining the DHT now would show the real address before a VPN could be chosen.
		currentPlan.Store(blockedPlan)
		e.setState("setup", "")
		return
	}
	// Until a bound plan exists, nothing may leave when a VPN is required (R1).
	if s.VPNAdapter != "" || s.RequireVPN {
		currentPlan.Store(blockedPlan)
	} else {
		currentPlan.Store(&netPlan{})
	}
	root, err := checkDownloadRoot(s.DownloadDir)
	if err != nil {
		e.setState("error", err.Error())
		return
	}
	e.root = root
	setNotContentIndexed(root)

	plan := &netPlan{}
	if s.VPNAdapter != "" {
		a, ok := findAdapter(s.VPNAdapter)
		if !ok || !a.Up || len(a.IPv4) == 0 {
			e.setState("vpn-missing", fmt.Sprintf("The VPN \"%s\" is not active: downloads are stopped until it is back.", s.VPNAdapter))
			return
		}
		plan = &netPlan{bindIP: a.IPv4[0], ifIndex: a.Index}
		plan.setDNS(a.DNS)
	} else if s.RequireVPN {
		msg := "You chose to download only through the VPN: select the VPN adapter in the settings."
		if e.settingsNotice != "" {
			msg = "Settings could not be read: downloads are stopped until you select the VPN adapter, or turn off \"Never download without the VPN\", and save the settings."
		}
		e.setState("vpn-missing", msg)
		return
	}
	currentPlan.Store(plan)

	user, err := e.blocklistLocked(s.BlocklistFile)
	if err != nil {
		e.setState("error", "Blocklist could not be read: "+err.Error())
		return
	}

	var pc storage.PieceCompletion
	if s.Incognito {
		pc = storage.NewMapPieceCompletion()
	} else {
		if err := os.MkdirAll(e.st.completionDir(), 0o700); err != nil {
			e.setState("error", err.Error())
			return
		}
		if pc, err = storage.NewBoltPieceCompletion(e.st.completionDir()); err != nil {
			e.setState("error", "Download state could not be read: "+err.Error())
			return
		}
	}
	stor := validatingStorage{
		ClientImplCloser: storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   root,
			FilePathMaker:   pathMaker(),
			PieceCompletion: pc,
			Logger:          slog.New(slog.DiscardHandler),
		}),
		root:  root,
		fresh: &e.fresh,
		onReject: func(ih metainfo.Hash, err error) {
			go e.rejectTorrent(ih.HexString(), err)
		},
	}

	var cl *torrent.Client
	for attempt := 0; attempt < 5; attempt++ {
		cfg := torrent.NewDefaultClientConfig()
		cfg.DataDir = root
		cfg.DefaultStorage = stor
		cfg.Slogger = slog.New(slog.DiscardHandler)
		// Always seed-capable: stopping is done per torrent by seedPolicyLocked, so changing the
		// seed mode needs no client restart (R8).
		cfg.Seed = true
		cfg.NoDHT = !s.DHT
		cfg.DisablePEX = !s.DHT
		cfg.DisableIPv6 = true
		cfg.NoDefaultPortForwarding = true
		cfg.DisableWebtorrent = true
		cfg.ListenPort = s.ListenPort
		if cfg.ListenPort == 0 {
			cfg.ListenPort = 49152 + rand.IntN(65535-49152)
		}
		cfg.HeaderObfuscationPolicy = torrent.HeaderObfuscationPolicy{Preferred: true, RequirePreferred: s.Encryption == "required"}
		if s.Encryption == "required" {
			cfg.CryptoProvides = mse.CryptoMethodRC4
		}
		cfg.IPBlocklist = peerRanger{allowLAN: s.AllowLANPeers, user: user}
		cfg.HTTPDialContext = plan.guardedDial
		cfg.TrackerDialContext = plan.guardedDial
		cfg.TrackerListenPacket = plan.listenPacket
		cfg.ListenPacket = plan.listenPeers(s.AllowLANPeers)
		// Generic identity instead of the library's own "-GT0003-" / "go.torrent".
		cfg.Bep20 = "-LT20B0-"
		cfg.ExtendedHandshakeClientVersion = "libtorrent/2.0.11"
		cfg.HTTPUserAgent = "libtorrent/2.0.11"
		cfg.DownloadRateLimiter = e.downLimit
		cfg.UploadRateLimiter = e.upLimit
		if plan.bound() {
			ip := plan.bindIP.String()
			cfg.ListenHost = func(string) string { return ip }
			cfg.DialForPeerConns = false // replaced by tcpPeerDialer, which is bound to the VPN
		}
		cl, err = torrent.NewClient(cfg)
		if err == nil || s.ListenPort != 0 {
			break
		}
	}
	if err != nil {
		stor.Close()
		e.setState("error", "Could not start: "+err.Error())
		return
	}
	if plan.bound() {
		cl.AddDialer(tcpPeerDialer{plan: plan, allowLAN: s.AllowLANPeers})
	}
	e.cl, e.stor, e.pieces, e.plan = cl, stor, pc, plan
	e.setState("running", "")
	for _, ih := range e.order {
		e.attachLocked(e.items[ih])
	}
}

// blocklistLocked returns the parsed blocklist at path. It is parsed again only when the path
// changes: UpdateSettings stores the copy it has just validated.
func (e *Engine) blocklistLocked(path string) (iplist.Ranger, error) {
	if path == "" {
		return nil, nil
	}
	if path == e.blocklistPath && e.blocklist != nil {
		return e.blocklist, nil
	}
	r, err := loadBlocklist(path)
	if err != nil {
		return nil, err
	}
	e.blocklistPath, e.blocklist = path, r
	return r, nil
}

func (e *Engine) stopLocked(state, msg string) {
	for _, it := range e.items {
		// The next client starts its counters from zero: fold this session into the base (R6).
		if it.t != nil {
			st := it.t.Stats()
			it.rec.Uploaded = it.baseUp + st.BytesWrittenData.Int64()
			it.rec.Downloaded = it.baseDown + st.BytesReadUsefulData.Int64()
		}
		it.baseUp, it.baseDown = it.rec.Uploaded, it.rec.Downloaded
		it.t = nil
		it.ready = false
		it.speedDn, it.speedUp = 0, 0
	}
	e.persistLocked()
	if e.cl != nil {
		// Close returns while tracker announces may still be dialing: they must fail closed.
		e.plan.retire()
		e.cl.Close()
		e.stor.Close()
		e.cl, e.stor, e.pieces = nil, nil, nil
	}
	if e.setup || e.settings.VPNAdapter != "" || e.settings.RequireVPN {
		currentPlan.Store(blockedPlan)
	}
	e.warning = ""
	e.setState(state, msg)
}

// Close stops the client for good. It is safe to call more than once.
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	e.closed = true
	e.stopLocked("stopped", "")
	// Keep the marker while some torrent still needs its post-crash check (R13), and name them: the
	// others are fine and must not be checked again at every start.
	if len(e.verifyNeeded) == 0 {
		_ = os.Remove(e.st.runningMarker())
	} else {
		left := strings.Join(slices.Sorted(maps.Keys(e.verifyNeeded)), "\n")
		_ = os.WriteFile(e.st.runningMarker(), []byte(left), 0o600)
	}
}

// Closed reports whether Close has run.
func (e *Engine) Closed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

// attachLocked adds a known torrent to the running client.
func (e *Engine) attachLocked(it *item) {
	if e.cl == nil || it.t != nil {
		return
	}
	var spec *torrent.TorrentSpec
	var err error
	mi := it.mi
	if mi == nil && !e.settings.Incognito && !it.incognito {
		mi, _ = os.ReadFile(e.st.torrentFile(it.rec.InfoHash))
	}
	if mi != nil {
		var m *metainfo.MetaInfo
		if m, err = metainfo.Load(bytes.NewReader(mi)); err == nil {
			spec, err = torrent.TorrentSpecFromMetaInfoErr(m)
		}
	} else {
		spec, err = torrent.TorrentSpecFromMagnetUri(it.rec.Magnet)
	}
	if err != nil {
		it.err = "Invalid torrent: " + err.Error()
		return
	}
	filterSpec(spec, e.settings.AllowLANPeers)
	spec.DisallowDataDownload = it.rec.Paused
	it.verifying = e.verifyNeeded[it.rec.InfoHash]
	spec.DisallowDataUpload = it.rec.Paused || it.seedDone || it.verifying
	t, _, err := e.cl.AddTorrentSpec(spec)
	if err != nil {
		it.err = err.Error()
		return
	}
	if it.rec.Paused || it.seedDone {
		t.SetMaxEstablishedConns(0)
	}
	it.t, it.err = t, ""
	it.lastUp, it.lastDown = 0, 0
	// The library only logs a full disk and stops, and the torrent would seem to be downloading.
	t.SetOnWriteChunkError(func(err error) { e.writeFailed(it, t, err) })
	go e.whenInfo(it, t)
}

// writeFailed pauses a torrent whose data cannot be written. The library calls it on a goroutine.
func (e *Engine) writeFailed(it *item, t *torrent.Torrent, cause error) {
	defer recoverQuiet()
	e.mu.Lock()
	defer e.mu.Unlock()
	if it.t != t || it.rec.Paused {
		return
	}
	it.err = "Paused, the data could not be written to the disk: " + cause.Error()
	e.pauseLocked(it)
	e.persistLocked()
}

func (e *Engine) pauseLocked(it *item) {
	it.rec.Paused = true
	it.t.DisallowDataDownload()
	it.t.DisallowDataUpload()
	it.t.SetMaxEstablishedConns(0)
}

// rejectTorrent drops a torrent whose metadata validatingStorage refused. It runs on its own
// goroutine because the storage calls back with the client lock held.
func (e *Engine) rejectTorrent(ih string, cause error) {
	defer recoverQuiet()
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok {
		return
	}
	if it.t != nil {
		it.t.Drop()
		it.t = nil
		it.ready = false
	}
	it.err = "Torrent rejected: " + cause.Error()
}

// filterSpec keeps only tracker and web seed URLs with schemes the app handles, and the peers a
// magnet names (x.pe) only when they are allowed IPv4 addresses. The library skips its blocklist
// when the port is not a number: "127.0.0.1:http" would reach this computer, and a host name
// would be resolved to any address.
func filterSpec(spec *torrent.TorrentSpec, allowLAN bool) {
	spec.PeerAddrs = slices.DeleteFunc(spec.PeerAddrs, func(a string) bool {
		ap, err := netip.ParseAddrPort(a)
		return err != nil || ap.Port() == 0 || !ap.Addr().Unmap().Is4() || !peerAddrAllowed(ap.Addr(), allowLAN)
	})
	var tiers [][]string
	for _, tier := range spec.Trackers {
		var ok []string
		for _, u := range tier {
			if p, err := url.Parse(u); err == nil && (p.Scheme == "http" || p.Scheme == "https" || p.Scheme == "udp") && p.Host != "" {
				ok = append(ok, u)
			}
		}
		if len(ok) > 0 {
			tiers = append(tiers, ok)
		}
	}
	spec.Trackers = tiers
	spec.Webseeds = slices.DeleteFunc(spec.Webseeds, func(u string) bool {
		p, err := url.Parse(u)
		return err != nil || (p.Scheme != "http" && p.Scheme != "https")
	})
	spec.Sources = slices.DeleteFunc(spec.Sources, func(u string) bool {
		p, err := url.Parse(u)
		return err != nil || (p.Scheme != "http" && p.Scheme != "https")
	})
}

func (e *Engine) whenInfo(it *item, t *torrent.Torrent) {
	defer recoverQuiet()
	select {
	case <-t.GotInfo():
	case <-t.Closed():
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if it.t != t {
		return
	}
	info := t.Info()
	if err := validateInfo(info, e.root); err != nil {
		t.Drop()
		it.t = nil
		it.err = "Torrent rejected: " + err.Error()
		return
	}
	if it.mi == nil {
		var buf bytes.Buffer
		m := t.Metainfo()
		if err := m.Write(&buf); err == nil {
			it.mi = buf.Bytes()
		}
	}
	if !e.settings.Incognito && !it.incognito && it.mi != nil {
		if _, err := os.Stat(e.st.torrentFile(it.rec.InfoHash)); err != nil {
			_ = e.st.saveTorrent(it.rec.InfoHash, it.mi)
		}
	}
	if it.rec.Fresh {
		if err := e.checkOverlapLocked(it, e.root); err != nil {
			t.Drop()
			it.t = nil
			it.err = "Torrent rejected: " + err.Error()
			return
		}
		it.rec.Fresh = false
	}
	it.files = filesMeta(t)
	it.rec.Name = info.BestName()
	desel := map[int]bool{}
	for _, i := range it.rec.Deselected {
		desel[i] = true
	}
	if !it.rec.Screened {
		// Files Explorer parses on its own start deselected; the user can still pick them.
		for i := range it.files {
			if !desel[i] && isExplorerParsed(filepath.Base(it.files[i].rel)) {
				desel[i] = true
				it.rec.Deselected = append(it.rec.Deselected, i)
			}
		}
		it.rec.Screened = true
	}
	for i, f := range t.Files() {
		if desel[i] {
			f.SetPriority(torrent.PiecePriorityNone)
		} else {
			f.Download()
		}
	}
	it.ready = true
	if it.verifying {
		// After a crash the saved piece state may not match the bytes on disk: re-hash first, and
		// decide on free space once the real completion is known.
		t.DisallowDataUpload()
		select {
		case e.verifyCh <- verifyJob{it: it, t: t}:
		default: // queue full: retried on the next attach
		}
	} else {
		e.checkSpaceLocked(it)
	}
	e.persistLocked()
}

var freeSpaceIn = freeSpace // replaced in tests

// checkSpaceLocked pauses a torrent whose remaining selected data does not fit on the disk.
func (e *Engine) checkSpaceLocked(it *item) {
	if it.t == nil || !it.ready {
		return
	}
	desel := it.deselected()
	var need int64
	for i, f := range it.t.Files() {
		if desel[i] {
			continue
		}
		// Windows gives a file all the space up to its highest written byte: the free space has
		// already paid for that part, even where the pieces are missing.
		have := f.BytesCompleted()
		if p, ok := e.filePathLocked(it, i); ok {
			for _, c := range []string{p, p + ".part"} {
				if fi, err := os.Lstat(c); err == nil && fi.Mode().IsRegular() {
					have = max(have, fi.Size())
				}
			}
		}
		need += max(0, f.Length()-have)
	}
	if free, err := freeSpaceIn(e.root); err == nil && need > int64(free) {
		it.err = fmt.Sprintf("Not enough disk space: %s needed, %s free.", humanBytes(need), humanBytes(int64(free)))
		e.pauseLocked(it)
	}
}

// verifyWorker re-hashes torrents one at a time (R14), so a crash with a large library does not
// saturate the disk.
func (e *Engine) verifyWorker() {
	for job := range e.verifyCh {
		e.runVerify(job)
	}
}

// markWorker writes the Mark of the Web without the lock: after a start every completed file is
// checked, and thousands of them would freeze the interface.
func (e *Engine) markWorker() {
	for job := range e.markCh {
		e.runMark(job)
	}
}

func (e *Engine) runMark(job markJob) {
	defer recoverQuiet()
	if err := writeMarkOfTheWeb(job.path); err == nil {
		setNotContentIndexed(job.path)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if job.it.markFails == nil {
		job.it.markFails = map[int]int{}
	}
	if job.it.markFails[job.file]++; job.it.markFails[job.file] < maxMarkTries {
		delete(job.it.marked, job.file) // the next tick queues it again
	}
}

func (e *Engine) runVerify(job verifyJob) {
	defer recoverQuiet()
	ih := job.it.rec.InfoHash
	e.mu.Lock()
	current := e.items[ih] == job.it && job.it.t == job.t && e.verifyNeeded[ih]
	e.mu.Unlock()
	if !current {
		return // removed, or re-attached to a newer client that queued its own job
	}
	err := job.t.VerifyData()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil || e.items[ih] != job.it || job.it.t != job.t {
		return // interrupted: still marked as needed, so it runs again on the next attach
	}
	delete(e.verifyNeeded, ih)
	it := job.it
	it.verifying = false
	if !it.rec.Paused && !it.seedDone {
		job.t.AllowDataUpload()
	}
	e.checkSpaceLocked(it)
}

// ---- user actions ----

var (
	errNotFound      = errors.New("torrent not found")
	errPausedFile    = errors.New("this torrent is paused: resume it to play a file that is not complete")
	errStillDeleting = errors.New("this torrent's files are still being deleted: try again in a few seconds")
)

func parseMagnet(m string) (*torrent.TorrentSpec, error) {
	m = strings.TrimSpace(m)
	if len(m) > maxMagnetLen {
		return nil, errors.New("magnet link too long")
	}
	if !strings.HasPrefix(strings.ToLower(m), "magnet:?") {
		return nil, errors.New("not a magnet link")
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(m)
	if err != nil {
		return nil, fmt.Errorf("invalid magnet link: %w", err)
	}
	if spec.InfoHash.IsZero() {
		return nil, errors.New("the magnet link has no v1 infohash (btih)")
	}
	return spec, nil
}

func (e *Engine) AddMagnet(m string) (string, error) {
	spec, err := parseMagnet(m)
	if err != nil {
		return "", err
	}
	ih := spec.InfoHash.HexString()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.items[ih]; ok {
		return ih, nil
	}
	if e.deleting[ih] {
		return "", errStillDeleting
	}
	it := &item{rec: record{InfoHash: ih, Magnet: strings.TrimSpace(m), Name: spec.DisplayName, Fresh: true, Added: time.Now()},
		marked: map[int]bool{}, incognito: e.settings.Incognito}
	e.items[ih] = it
	e.order = append(e.order, ih)
	e.fresh.Store(ih, true)
	e.attachLocked(it)
	e.persistLocked()
	return ih, nil
}

func (e *Engine) AddTorrentFile(data []byte) (string, error) {
	if len(data) > maxTorrentFileSize {
		return "", errors.New(".torrent file too large")
	}
	m, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		return "", errors.New("invalid .torrent file")
	}
	info, err := m.UnmarshalInfo()
	if err != nil {
		return "", errors.New("invalid .torrent file")
	}
	e.mu.Lock()
	root := e.root
	e.mu.Unlock()
	if root == "" {
		root = e.Settings().DownloadDir
	}
	if err := validateInfo(&info, root); err != nil {
		return "", fmt.Errorf("torrent rejected: %w", err)
	}
	ih := m.HashInfoBytes().HexString()
	e.mu.Lock()
	_, known := e.items[ih]
	e.mu.Unlock()
	if !known {
		if err := checkNothingThere(&info, root); err != nil {
			return "", fmt.Errorf("torrent not added: %w", err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if it, ok := e.items[ih]; ok {
		if it.t == nil && it.err != "" {
			// Its saved .torrent may be the problem: this one is good.
			it.mi = data
			if !e.settings.Incognito && !it.incognito {
				_ = e.st.saveTorrent(ih, data)
			}
			e.attachLocked(it)
		}
		return ih, nil
	}
	if e.deleting[ih] {
		return "", errStillDeleting
	}
	it := &item{rec: record{InfoHash: ih, Name: info.BestName(), Fresh: true, Added: time.Now()}, mi: data, marked: map[int]bool{},
		incognito: e.settings.Incognito}
	if err := e.checkOverlapLocked(it, root); err != nil {
		return "", fmt.Errorf("torrent not added: %w", err)
	}
	e.items[ih] = it
	e.order = append(e.order, ih)
	e.fresh.Store(ih, true)
	if !e.settings.Incognito {
		_ = e.st.saveTorrent(ih, data)
	}
	e.attachLocked(it)
	e.persistLocked()
	return ih, nil
}

func (e *Engine) SetPaused(ih string, paused bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok {
		return errNotFound
	}
	it.rec.Paused = paused
	if !paused {
		it.err = ""
	}
	if t := it.t; t != nil {
		if paused {
			t.DisallowDataDownload()
			t.DisallowDataUpload()
			t.SetMaxEstablishedConns(0)
		} else {
			t.AllowDataDownload()
			// Seeding is over: resuming must not reopen the connections the seed policy closed.
			if !it.seedDone {
				t.SetMaxEstablishedConns(defaultMaxConns)
				if !it.verifying {
					t.AllowDataUpload()
				}
			}
			if !it.verifying { // otherwise checked at the end of the verification
				e.checkSpaceLocked(it)
			}
		}
	} else if !paused {
		e.attachLocked(it)
	}
	e.refreshLocked()
	e.persistLocked()
	return nil
}

func (e *Engine) SetFileSelected(ih string, index int, selected bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok {
		return errNotFound
	}
	if index < 0 || index >= e.fileCountLocked(it) {
		return errors.New("file not found")
	}
	it.rec.Deselected = slices.DeleteFunc(it.rec.Deselected, func(i int) bool { return i == index })
	if !selected {
		it.rec.Deselected = append(it.rec.Deselected, index)
	}
	if it.t != nil && it.ready {
		files := it.t.Files()
		if selected {
			files[index].Download()
			it.leaveSeedDone()
			if !it.rec.Paused && !it.verifying {
				e.checkSpaceLocked(it)
			}
		} else {
			files[index].SetPriority(torrent.PiecePriorityNone)
		}
	}
	e.refreshLocked() // the next poll must not show the old choice
	e.persistLocked()
	return nil
}

// leaveSeedDone reopens the connections the seed policy had closed, because there is something to
// download again: without them the file would never start (R7).
func (it *item) leaveSeedDone() {
	if !it.seedDone {
		return
	}
	it.seedDone = false
	if it.rec.Paused {
		return // SetPaused does the rest on resume
	}
	it.t.SetMaxEstablishedConns(defaultMaxConns)
	if !it.verifying {
		it.t.AllowDataUpload()
	}
}

// fileCountLocked returns how many files the torrent has, from the running torrent or from its
// metainfo; 0 while the metadata is unknown.
func (e *Engine) fileCountLocked(it *item) int {
	if it.t != nil && it.ready {
		return len(it.t.Files())
	}
	mi := it.mi
	if mi == nil && !e.settings.Incognito && !it.incognito {
		mi, _ = os.ReadFile(e.st.torrentFile(it.rec.InfoHash))
	}
	if mi == nil {
		return 0
	}
	m, err := metainfo.Load(bytes.NewReader(mi))
	if err != nil {
		return 0
	}
	info, err := m.UnmarshalInfo()
	if err != nil {
		return 0
	}
	return len(info.UpvertedFiles())
}

func (e *Engine) Remove(ih string, deleteFiles bool) error {
	root, paths, err := e.forget(ih, deleteFiles)
	if err != nil {
		return err
	}
	// Deleting can wait on antivirus scanners or players holding a file: never under the lock (R15).
	if len(paths) > 0 {
		go func() {
			defer recoverQuiet()
			defer e.doneDeleting(ih)
			deleteData(root, paths)
		}()
	}
	return nil
}

func (e *Engine) doneDeleting(ih string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.deleting, ih)
}

// forget removes the torrent from the engine and returns the data paths to delete, if asked.
func (e *Engine) forget(ih string, deleteFiles bool) (string, []string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok {
		return "", nil, errNotFound
	}
	root := e.dataRootLocked()
	var paths []string
	if deleteFiles {
		var err error
		if !it.rec.Fresh { // otherwise nothing was written: whatever is there is the user's
			if paths, err = e.dataPathsLocked(it, root); err != nil {
				return "", nil, err
			}
			used := e.pathsOfOthersLocked(it, root)
			paths = slices.DeleteFunc(paths, func(p string) bool { return used[strings.ToLower(p)] })
		}
	}
	if it.t != nil {
		it.t.Drop()
		it.t = nil
	}
	delete(e.items, ih)
	delete(e.verifyNeeded, ih)
	e.fresh.Delete(ih)
	if len(paths) > 0 {
		if e.deleting == nil {
			e.deleting = map[string]bool{}
		}
		e.deleting[ih] = true // cleared by Remove's goroutine once the files are gone
	}
	e.order = slices.DeleteFunc(e.order, func(s string) bool { return s == ih })
	_ = os.Remove(e.st.torrentFile(ih))
	e.forgetPiecesLocked(ih)
	e.persistLocked()
	return root, paths, nil
}

// forgetPiecesLocked deletes the torrent's entry from the piece database, which would otherwise
// keep the infohash of every torrent ever removed (V-07).
func (e *Engine) forgetPiecesLocked(ih string) {
	pc := e.pieces
	if pc == nil {
		// The client is stopped. Opening the database would create it: only if it is there.
		if entries, err := os.ReadDir(e.st.completionDir()); err != nil || len(entries) == 0 {
			return
		}
		var err error
		if pc, err = storage.NewBoltPieceCompletion(e.st.completionDir()); err != nil {
			return
		}
		defer pc.Close()
	}
	var h metainfo.Hash
	if d, ok := pc.(storage.PieceCompletionTorrentDeleter); ok && h.FromHexString(ih) == nil {
		_ = d.DeleteTorrent(h)
	}
}

// pathsOfOthersLocked returns, in lower case, every path the other torrents of the list may write:
// the same content published twice has two infohashes but one place on disk.
func (e *Engine) pathsOfOthersLocked(it *item, root string) map[string]bool {
	used := map[string]bool{}
	for _, other := range e.items {
		if other == it {
			continue
		}
		ps, _ := e.dataPathsLocked(other, root)
		for _, p := range ps {
			used[strings.ToLower(p)] = true
		}
	}
	return used
}

// checkOverlapLocked refuses a new torrent that would write the files of another one in the list.
func (e *Engine) checkOverlapLocked(it *item, root string) error {
	paths, err := e.dataPathsLocked(it, root)
	if err != nil {
		return err
	}
	used := e.pathsOfOthersLocked(it, root)
	for _, p := range paths {
		if used[strings.ToLower(p)] {
			return fmt.Errorf("another torrent in the list already uses %s", p)
		}
	}
	return nil
}

func (e *Engine) dataRootLocked() string {
	if e.root != "" {
		return e.root
	}
	return filepath.Clean(e.settings.DownloadDir)
}

// dataPathsLocked lists every path a torrent may have written, from the running torrent or,
// when the client is stopped, from the saved metainfo (R5).
func (e *Engine) dataPathsLocked(it *item, root string) ([]string, error) {
	var info *metainfo.Info
	if it.t != nil && it.ready {
		info = it.t.Info()
	} else {
		mi := it.mi
		if mi == nil {
			mi, _ = os.ReadFile(e.st.torrentFile(it.rec.InfoHash))
		}
		if mi == nil {
			if it.rec.Magnet == "" {
				return nil, errors.New("cannot read the torrent to find its files")
			}
			return nil, nil // metadata never arrived: nothing was written
		}
		m, err := metainfo.Load(bytes.NewReader(mi))
		if err != nil {
			return nil, errors.New("cannot read the torrent to find its files")
		}
		in, err := m.UnmarshalInfo()
		if err != nil {
			return nil, errors.New("cannot read the torrent to find its files")
		}
		info = &in
	}
	var paths []string
	files := info.UpvertedFiles()
	dir := torrentDirName(info)
	for i := range files {
		if isPadding(&files[i]) {
			continue
		}
		p := filepath.Join(root, safeRelPathIn(dir, &files[i]))
		if isInside(root, p) {
			paths = append(paths, p, p+".part")
		}
	}
	return paths, nil
}

func deleteData(root string, paths []string) {
	defer recoverQuiet()
	for _, p := range paths {
		// A folder replaced by a junction since the download would lead the deletion elsewhere.
		if isInside(root, p) && checkNoReparsePoints(root, filepath.Dir(p)) == nil {
			removeWithRetry(p)
		}
	}
	for _, p := range paths {
		for d := filepath.Dir(p); isInside(root, d) && d != root; d = filepath.Dir(d) {
			if os.Remove(d) != nil {
				break
			}
		}
	}
}

// filePathLocked returns where file i is (or will be) on disk.
func (e *Engine) filePathLocked(it *item, i int) (string, bool) {
	if it.files == nil && (it.t == nil || !it.ready) || e.root == "" {
		return "", false
	}
	files := it.metaLocked()
	if i < 0 || i >= len(files) {
		return "", false
	}
	p := filepath.Join(e.root, files[i].rel)
	if !isInside(e.root, p) {
		return "", false
	}
	return p, true
}

// ExistingFilePath is the path to show in Explorer: the final file or its .part while incomplete.
func (e *Engine) ExistingFilePath(ih string, i int) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok {
		return "", errNotFound
	}
	p, ok := e.filePathLocked(it, i)
	if !ok {
		return "", errNotFound
	}
	for _, c := range []string{p, p + ".part"} {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return filepath.Dir(p), nil
}

// File returns the torrent file for streaming.
func (e *Engine) File(ih string, i int) (*torrent.File, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[ih]
	if !ok || it.t == nil || !it.ready {
		return nil, errNotFound
	}
	files := it.t.Files()
	if i < 0 || i >= len(files) {
		return nil, errNotFound
	}
	if it.rec.Paused && files[i].BytesCompleted() < files[i].Length() {
		// The missing pieces would never come, and the player would wait forever.
		return nil, errPausedFile
	}
	return files[i], nil
}

func (e *Engine) Settings() Settings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings
}

// UpdateSettings saves the new settings and restarts the client when a network setting changed.
func (e *Engine) UpdateSettings(s Settings) error {
	s.normalize()
	s.Unconfirmed = false
	if s.DownloadDir != "" {
		if _, err := checkDownloadRoot(s.DownloadDir); err != nil {
			return err
		}
	}
	// Parsed once, outside the lock, and handed to the restart below.
	blocklist, err := loadBlocklist(s.BlocklistFile)
	if err != nil {
		return fmt.Errorf("cannot read the blocklist: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errClosing
	}
	// Saved first: if the disk refuses, nothing has changed yet.
	if err := e.st.saveSettings(s); err != nil {
		return err
	}
	e.setup = false
	setLanguage(s.Language)
	if blocklist != nil {
		e.blocklistPath, e.blocklist = s.BlocklistFile, blocklist
	}
	wasIncognito := e.settings.Incognito
	if wasIncognito && !s.Incognito {
		// Before the new settings apply, or stopLocked would save these torrents.
		e.forgetIncognitoLocked()
		// Entering incognito had deleted the saved .torrent files: without them the torrents still
		// in the list could not start again.
		for ih, it := range e.items {
			if it.mi != nil {
				_ = e.st.saveTorrent(ih, it.mi)
			}
		}
	}
	e.settings = s
	e.applyLimits()
	e.settingsNotice = ""
	entering := s.Incognito && !wasIncognito
	if entering {
		// The saved .torrent files are about to go: keep in memory the ones still to be read.
		for ih, it := range e.items {
			if it.mi == nil {
				it.mi, _ = os.ReadFile(e.st.torrentFile(ih))
			}
		}
	}
	var cleared error
	if s.networkKey() != e.netKey || e.cl == nil || entering {
		e.stopLocked("stopped", "")
		if entering {
			// Entering incognito removes the saved history. The client is stopped first because
			// Windows cannot delete the piece database while it is open (R4).
			cleared = e.clearSavedLocked()
		}
		e.startLocked()
	}
	if cleared != nil {
		return fmt.Errorf("incognito mode is on, but part of the saved history could not be deleted: %w", cleared)
	}
	return nil
}

// forgetIncognitoLocked drops the torrents added in incognito when it ends. Kept running, they
// would go into the piece database of the new client, and so into the history. Their downloaded
// files stay where they are.
func (e *Engine) forgetIncognitoLocked() {
	for ih, it := range e.items {
		if !it.incognito {
			continue
		}
		if it.t != nil {
			it.t.Drop()
			it.t = nil
		}
		delete(e.items, ih)
		delete(e.verifyNeeded, ih)
		e.fresh.Delete(ih)
	}
	e.order = slices.DeleteFunc(e.order, func(ih string) bool { return e.items[ih] == nil })
}

// ClearHistory forgets every torrent and deletes the saved state. The client is stopped first,
// because Windows cannot delete the piece database while it is open (R4), and started again only
// if it was running: a "VPN missing" or error state is kept, so the automatic retry still applies.
func (e *Engine) ClearHistory() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errClosing
	}
	running := e.cl != nil
	state, msg := e.state, e.stateMsg
	if running {
		state, msg = "stopped", ""
	}
	e.stopLocked(state, msg)
	e.items = map[string]*item{}
	e.order = nil
	e.fresh.Clear()
	clear(e.verifyNeeded)
	err := e.clearSavedLocked()
	if running {
		e.startLocked()
	}
	return err
}

// clearSavedLocked deletes the saved history. An unreadable torrents.json goes with it, so its
// notice ends and the list can be saved again.
func (e *Engine) clearSavedLocked() error {
	if err := e.st.clearHistory(); err != nil {
		return err
	}
	e.recordsNotice, e.noPersist = "", false
	return nil
}

func (e *Engine) QueueExternal(m string) (pendingAdd, error) {
	spec, err := parseMagnet(m)
	if err != nil {
		return pendingAdd{}, err
	}
	p := pendingAdd{ID: randomToken(12), Magnet: strings.TrimSpace(m), Name: displayName(spec.DisplayName), Hash: spec.InfoHash.HexString()}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return pendingAdd{}, errClosing // the sender retries, then starts in this instance's place
	}
	if len(e.pending) >= 20 {
		return pendingAdd{}, errors.New("too many pending requests")
	}
	e.pending = append(e.pending, p)
	return p, nil
}

func (e *Engine) ResolvePending(id string, accept bool) error {
	p, ok := e.takePending(id)
	if !ok {
		return errNotFound
	}
	if accept {
		_, err := e.AddMagnet(p.Magnet)
		return err
	}
	return nil
}

func (e *Engine) takePending(id string) (pendingAdd, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.pending {
		if e.pending[i].ID == id {
			p := e.pending[i]
			e.pending = slices.Delete(e.pending, i, i+1)
			return p, true
		}
	}
	return pendingAdd{}, false
}

// ---- periodic work ----

func (e *Engine) loop() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for range tick.C {
		n++
		e.tick(n)
	}
}

func (e *Engine) tick(n int) {
	defer recoverQuiet()
	if n%4 == 1 {
		// System calls run outside the lock so the UI is never blocked by them (R16).
		e.mu.Lock()
		plan, running := e.plan, e.cl != nil
		e.mu.Unlock()
		w := networkWarning(plan, running)
		e.mu.Lock()
		if (e.cl != nil) == running && e.plan == plan {
			e.warning = w
		}
		e.mu.Unlock()
	}
	var probe *vpnProbe
	if n%2 == 0 {
		e.mu.Lock()
		name := e.settings.VPNAdapter
		e.mu.Unlock()
		if name != "" {
			a, ok := findAdapter(name)
			probe = &vpnProbe{name: name, a: a, ok: ok}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	// The adapter was read without the lock: skip it if the user picked another one meanwhile.
	if probe != nil && probe.name == e.settings.VPNAdapter {
		e.checkVPNLocked(probe.a, probe.ok)
	}
	if e.cl == nil && e.state == "error" && e.settings.VPNAdapter == "" && !time.Now().Before(e.retryAt) {
		// For example a USB drive that was not plugged in yet, or a busy port.
		e.startLocked()
		e.scheduleRetryLocked()
	}
	e.refreshLocked()
	if time.Since(e.lastSave) > 15*time.Second {
		e.persistLocked()
	}
}

// networkWarning reports conditions that do not leak the app's own traffic but that the user
// should know about: the VPN is not Windows' default route, or an IPv6 tunnel is active.
func networkWarning(plan *netPlan, running bool) string {
	var w []string
	if running && plan.bound() {
		if idx, err := bestInterfaceTo(netip.MustParseAddr("1.1.1.1")); err == nil && idx != plan.ifIndex {
			w = append(w, "The VPN is not Windows' default route: Locksalot's traffic stays bound to the VPN, but other programs' traffic does not.")
		}
	}
	if list, err := listAdapters(); err == nil {
		for _, a := range list {
			d := strings.ToLower(a.Name + " " + a.Desc)
			if a.Up && (strings.Contains(d, "teredo") || strings.Contains(d, "6to4") || strings.Contains(d, "isatap")) {
				w = append(w, "A Windows IPv6 tunnel is active ("+a.Name+"): Locksalot uses IPv4 only, but other programs may bypass the VPN.")
				break
			}
		}
	}
	return strings.Join(w, "\n")
}

// recoverQuiet keeps a bug in one goroutine from crashing the app (and from printing a dump).
func recoverQuiet() {
	_ = recover()
}

// removeWithRetry tolerates antivirus scanners or the indexer briefly holding the file (V-21).
func removeWithRetry(p string) {
	for i := range 5 {
		err := os.Remove(p)
		if err == nil || os.IsNotExist(err) {
			return
		}
		if i < 4 {
			time.Sleep(time.Duration(100<<i) * time.Millisecond)
		}
	}
}

// vpnProbe is the VPN adapter as tick read it, outside the lock (R16).
type vpnProbe struct {
	name string
	a    adapter
	ok   bool
}

// checkVPNLocked stops everything when the VPN adapter disappears or changes address, and
// restarts automatically when it is back. Sockets are bound to the VPN address, so traffic
// cannot leak in the meantime: this only keeps the interface honest.
func (e *Engine) checkVPNLocked(a adapter, ok bool) {
	name := e.settings.VPNAdapter
	if name == "" {
		return
	}
	up := ok && a.Up && len(a.IPv4) > 0
	switch {
	case e.cl != nil && vpnChanged(e.plan, a, up):
		e.stopLocked("vpn-missing", fmt.Sprintf("The VPN \"%s\" disconnected: downloads stopped so that your IP is not exposed.", name))
		if up {
			e.startLocked() // address changed: restart on the new one
			e.scheduleRetryLocked()
		}
	case e.cl == nil && up && (e.state == "vpn-missing" || e.state == "error") && !time.Now().Before(e.retryAt):
		// Keep trying while the VPN is up: a fresh VPN address may not be usable yet (R3).
		e.startLocked()
		e.scheduleRetryLocked()
	case e.cl != nil:
		e.plan.setDNS(a.DNS)
	}
}

// vpnChanged reports whether the plan no longer matches the adapter: gone, down, another
// address, or the same address on another interface (the plan binds to the interface index too).
func vpnChanged(plan *netPlan, a adapter, up bool) bool {
	return !up || a.Index != plan.ifIndex || !slices.Contains(a.IPv4, plan.bindIP)
}

func (e *Engine) scheduleRetryLocked() {
	if e.cl != nil {
		e.retryDelay, e.retryAt = 0, time.Time{}
		return
	}
	e.retryDelay = min(max(2*e.retryDelay, 2*time.Second), time.Minute)
	e.retryAt = time.Now().Add(e.retryDelay)
}

func (e *Engine) refreshLocked() {
	// The speeds use the time really elapsed: a tick can come late (a restart holding the lock),
	// and user actions refresh the views in between, too soon to measure anything.
	now := time.Now()
	secs := 1.0
	if !e.lastTick.IsZero() {
		secs = now.Sub(e.lastTick).Seconds()
	}
	measure := secs >= 0.5
	if measure {
		e.lastTick = now
	}
	views := make([]TorrentView, 0, len(e.order))
	for _, ih := range e.order {
		it := e.items[ih]
		v := TorrentView{InfoHash: ih, Name: displayName(it.rec.Name), State: "stopped", Error: it.err}
		if v.Name == "" {
			v.Name = ih
		}
		t := it.t
		switch {
		case t == nil && it.rec.Paused:
			v.State = "paused"
		case it.err != "" && t == nil:
			v.State = "error"
		case t == nil:
			v.State = "stopped"
		case !it.ready:
			v.State = "metadata"
			if it.rec.Paused {
				v.State = "paused"
			}
		}
		if t != nil {
			st := t.Stats()
			up := st.BytesWrittenData.Int64()
			down := st.BytesReadUsefulData.Int64()
			if measure && (it.lastUp != 0 || it.lastDown != 0) {
				it.speedUp = 0.6*it.speedUp + 0.4*float64(up-it.lastUp)/secs
				it.speedDn = 0.6*it.speedDn + 0.4*float64(down-it.lastDown)/secs
			}
			if measure {
				it.lastUp, it.lastDown = up, down
			}
			it.rec.Uploaded = it.baseUp + up
			it.rec.Downloaded = it.baseDown + down
			v.Down, v.Up = max(it.speedDn, 0), max(it.speedUp, 0)
			v.Peers, v.Seeds = st.ActivePeers, st.ConnectedSeeders
		}
		if t != nil && it.ready {
			e.fillFilesLocked(it, &v)
			it.lastFiles = v.Files
		} else if t == nil {
			it.fillLastFiles(&v)
		}
		if v.Size > 0 {
			v.Ratio = float64(it.rec.Uploaded) / float64(v.Size)
		}
		views = append(views, v)
	}
	e.views = views
}

// deselected returns the indexes of the files the user left out.
func (it *item) deselected() map[int]bool {
	m := map[int]bool{}
	for _, i := range it.rec.Deselected {
		m[i] = true
	}
	return m
}

// fillLastFiles shows the last known progress while the client is stopped, for example with the
// VPN down.
func (it *item) fillLastFiles(v *TorrentView) {
	if it.lastFiles == nil {
		return
	}
	v.HasInfo = true
	v.Files = slices.Clone(it.lastFiles)
	desel := it.deselected()
	for i := range v.Files {
		f := &v.Files[i]
		if f.Selected = !desel[i]; f.Selected {
			v.Size += f.Size
			v.Done += f.Done
		}
	}
}

func (e *Engine) fillFilesLocked(it *item, v *TorrentView) {
	t := it.t
	v.HasInfo = true
	desel := it.deselected()
	allDone, selected := true, 0
	meta := it.metaLocked()
	for i, f := range t.Files() {
		fv := FileView{
			Index: i, Path: meta[i].path, Size: f.Length(), Done: f.BytesCompleted(), Selected: !desel[i],
		}
		fv.Complete = fv.Done >= fv.Size
		fv.Dangerous, fv.Media = meta[i].dangerous, meta[i].media
		if fv.Selected {
			selected++
			v.Size += fv.Size
			v.Done += fv.Done
			if !fv.Complete {
				allDone = false
			}
		}
		if fv.Complete && fv.Size > 0 && !it.marked[i] && !it.verifying {
			if p, ok := e.filePathLocked(it, i); ok {
				select {
				case e.markCh <- markJob{it: it, file: i, path: p}:
					it.marked[i] = true
				default: // queue full: next tick
				}
			}
		}
		v.Files = append(v.Files, fv)
	}
	switch {
	case it.rec.Paused:
		v.State = "paused"
	case it.verifying:
		v.State = "verifying"
	case selected == 0:
		v.State = "nofiles"
	case allDone:
		v.State = e.seedPolicyLocked(it, v.Size)
	default:
		it.leaveSeedDone() // for example a file deleted from the disk after seeding ended
		v.State = "downloading"
		if v.Down >= 1024 { // slower than this is a stall, and the estimate means nothing
			v.ETA = int64(float64(v.Size-v.Done) / v.Down)
		}
	}
}

// seedPolicyLocked applies P-08 once everything selected is downloaded.
func (e *Engine) seedPolicyLocked(it *item, size int64) string {
	stop := false
	switch e.settings.SeedMode {
	case "stop":
		stop = true
	case "ratio":
		stop = it.rec.Uploaded >= size
	}
	if stop && !it.seedDone {
		it.seedDone = true
		it.t.DisallowDataUpload()
		it.t.SetMaxEstablishedConns(0)
	}
	if !stop && it.seedDone {
		it.seedDone = false
		it.t.SetMaxEstablishedConns(defaultMaxConns)
		it.t.AllowDataUpload()
	}
	if it.seedDone {
		return "completed"
	}
	return "seeding"
}

func safeRelPathForFile(t *torrent.Torrent, f *torrent.File) string {
	fi := f.FileInfo()
	return safeRelPath(t.Info(), &fi)
}

// metaLocked returns what never changes about the files, computing it the first time.
func (it *item) metaLocked() []fileMeta {
	if it.files == nil {
		it.files = filesMeta(it.t)
	}
	return it.files
}

func filesMeta(t *torrent.Torrent) []fileMeta {
	dir := torrentDirName(t.Info())
	out := make([]fileMeta, 0, len(t.Files()))
	for _, f := range t.Files() {
		fi := f.FileInfo()
		rel := safeRelPathIn(dir, &fi)
		name := filepath.Base(rel)
		out = append(out, fileMeta{rel: rel, path: displayName(f.DisplayPath()), media: mediaKind(name), dangerous: isDangerous(name)})
	}
	return out
}

func (e *Engine) persistLocked() {
	e.lastSave = time.Now()
	if e.settings.Incognito || e.noPersist {
		return
	}
	recs := make([]record, 0, len(e.order))
	for _, ih := range e.order {
		if it := e.items[ih]; !it.incognito {
			recs = append(recs, it.rec)
		}
	}
	_ = e.st.saveRecords(recs)
}

type Snapshot struct {
	State    string        `json:"state"`
	Message  string        `json:"message"`
	VPN      string        `json:"vpn"`
	VPNIP    string        `json:"vpnIp"`
	Port     int           `json:"port"`
	Torrents []TorrentView `json:"torrents"`
	Pending  []pendingAdd  `json:"pending"`
	Incog    bool          `json:"incognito"`
	// Torrents added in incognito: leaving it removes them from the list.
	IncogTorrents int `json:"incognitoTorrents"`
	// InTray is set by the server: the window is hidden, so the interface can slow down.
	InTray  bool   `json:"inTray"`
	Warning string `json:"warning"` // one notice per line
}

// Snapshot returns the state for the interface, with the files of the torrents in withFiles only:
// it is asked every second, and a torrent can have 10,000 files.
func (e *Engine) Snapshot(withFiles ...string) Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Copies: the result is JSON-encoded after the lock is released (R9).
	views := make([]TorrentView, len(e.views))
	for i, v := range e.views {
		v.FileCount = len(v.Files)
		if slices.Contains(withFiles, v.InfoHash) {
			v.Files = slices.Clone(v.Files)
		} else {
			v.Files = nil
		}
		views[i] = v
	}
	notices := slices.DeleteFunc([]string{e.settingsNotice, e.recordsNotice, e.warning}, func(s string) bool { return s == "" })
	s := Snapshot{State: e.state, Message: e.stateMsg, VPN: e.settings.VPNAdapter, Torrents: views,
		Pending: slices.Clone(e.pending), Incog: e.settings.Incognito, Warning: strings.Join(notices, "\n")}
	for _, it := range e.items {
		if it.incognito {
			s.IncogTorrents++
		}
	}
	if e.cl != nil {
		s.Port = e.cl.LocalPort()
		if e.plan.bound() {
			s.VPNIP = e.plan.bindIP.String()
		}
	}
	if s.Torrents == nil {
		s.Torrents = []TorrentView{}
	}
	if s.Pending == nil {
		s.Pending = []pendingAdd{}
	}
	return s
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// DebugStatus returns the library's status dump (only exposed with LOCKSALOT_DEBUG set).
func (e *Engine) DebugStatus() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cl == nil {
		return "client stopped: " + e.stateMsg
	}
	var b strings.Builder
	e.cl.WriteStatus(&b)
	return b.String()
}

// PublicIP asks an external service which address the Internet sees. It is only called when the
// user clicks the eye icon, and it goes through the same path as torrent traffic: with the
// kill-switch on it leaves from the VPN, so it shows the VPN's exit address.
func (e *Engine) PublicIP(ctx context.Context) (string, error) {
	e.mu.Lock()
	plan := e.plan
	vpnRequired := e.settings.VPNAdapter != "" || e.settings.RequireVPN
	setup := e.setup
	if e.cl == nil {
		plan = nil
	}
	if ip, ok := e.publicIP, time.Since(e.publicIPAt) < time.Minute; ok && ip != "" && plan != nil && e.publicIPVia == plan {
		e.mu.Unlock()
		return ip, nil
	}
	via := plan
	e.mu.Unlock()
	if setup {
		return "", errors.New("choose a connection in Settings first")
	}
	// With a VPN configured the check only ever leaves through it (R2).
	if vpnRequired && !plan.bound() {
		return "", errors.New("VPN not active: the IP check only goes through the VPN")
	}
	if plan == nil {
		plan = &netPlan{}
	}
	// A transport per call, with no idle connections left behind bound to a plan that may retire.
	tr := &http.Transport{
		DialContext:       plan.guardedDial,
		ForceAttemptHTTP2: true,
		Proxy:             nil,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:       8 * time.Second,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var lastErr error
	for _, u := range []string{"https://api.ipify.org", "https://icanhazip.com"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("User-Agent", "curl/8.0")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		ip, perr := netip.ParseAddr(strings.TrimSpace(string(b)))
		if err != nil || resp.StatusCode != http.StatusOK || perr != nil {
			lastErr = errors.New("invalid response from " + u)
			continue
		}
		e.mu.Lock()
		e.publicIP, e.publicIPAt, e.publicIPVia = ip.String(), time.Now(), via
		e.mu.Unlock()
		return ip.String(), nil
	}
	return "", fmt.Errorf("public IP not available: %v", lastErr)
}

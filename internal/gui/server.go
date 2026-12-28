// Package gui serves a small web page on this computer that walks through
// pair, export and inject without the command line. By default the page is
// only reachable from this computer; Config.Listen can open it to the local
// network. Either way it needs the secret in its address.
package gui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/preswifi/mv2ios/internal/archive"
	"github.com/preswifi/mv2ios/internal/gmessages"
	"github.com/preswifi/mv2ios/internal/iosbackup"
)

// DonateURL is the "Buy me a coffee" link shown in the app. Leave it empty to
// hide the button.
const DonateURL = "https://buymeacoffee.com/blakeriding"

//go:embed index.html
var indexHTML []byte

// Config holds the paths the command line also uses.
type Config struct {
	Version     string
	SessionPath string
	UndoRoot    string
	// Listen is the address to serve on. Empty means 127.0.0.1 on a random
	// port. A non-loopback address such as 0.0.0.0:8080 lets other computers
	// on the network open the page.
	Listen string
}

// event is one message pushed to the page.
type event struct {
	Kind string `json:"kind"` // log, emoji, qr, done, error, paste
	Text string `json:"text,omitempty"`
	Job  string `json:"job,omitempty"`
	Data any    `json:"data,omitempty"`
}

type server struct {
	cfg   Config
	token string

	mu      sync.Mutex
	job     string // name of the running job, empty when idle
	cancel  context.CancelFunc
	history []event
	running sync.WaitGroup
	closing bool // quitting: no new job may start
	subs    map[chan event]struct{}
}

// Run starts the page, opens it in the default browser, and serves until ctx ends.
func Run(ctx context.Context, cfg Config) error {
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	s := &server{cfg: cfg, token: hex.EncodeToString(secret), subs: map[chan event]struct{}{}}

	listen := cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	tcp := ln.Addr().(*net.TCPAddr)
	port := fmt.Sprint(tcp.Port)

	// The address the browser on this computer opens.
	localIP := tcp.IP
	if localIP.IsUnspecified() {
		localIP = net.IPv4(127, 0, 0, 1)
	}
	addr := net.JoinHostPort(localIP.String(), port)
	url := fmt.Sprintf("http://%s/?t=%s", addr, s.token)

	hosts := map[string]bool{addr: true}
	var lanURLs []string
	if !tcp.IP.IsLoopback() {
		for _, ip := range lanIPs(tcp.IP) {
			h := net.JoinHostPort(ip, port)
			hosts[h] = true
			lanURLs = append(lanURLs, fmt.Sprintf("http://%s/?t=%s", h, s.token))
		}
		if name, err := os.Hostname(); err == nil && name != "" {
			name = strings.ToLower(strings.TrimSuffix(name, ".local"))
			hosts[net.JoinHostPort(name, port)] = true
			hosts[net.JoinHostPort(name+".local", port)] = true
		}
		hosts[net.JoinHostPort("localhost", port)] = true
	}
	// Browsers leave the default port out of the Host header.
	if port == "80" {
		for h := range hosts {
			hosts[strings.TrimSuffix(h, ":80")] = true
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /api/state", s.state)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("POST /api/pair", s.pair)
	mux.HandleFunc("POST /api/export", s.export)
	mux.HandleFunc("POST /api/inject", s.inject)
	mux.HandleFunc("POST /api/verify", s.verify)
	mux.HandleFunc("POST /api/undo", s.undo)
	mux.HandleFunc("POST /api/unpair", s.unpair)
	mux.HandleFunc("POST /api/cancel", s.cancelJob)

	srv := &http.Server{Handler: s.guard(hosts, mux), ReadHeaderTimeout: 10 * time.Second,
		// Ends the open event streams on quit.
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		s.mu.Lock()
		s.closing = true
		if s.cancel != nil {
			s.cancel()
		}
		if s.job != "" {
			fmt.Printf("\nWaiting for the %s step to finish. Press Ctrl+C again to quit anyway.\n", s.job)
		}
		s.mu.Unlock()
		shutdown, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		srv.Shutdown(shutdown)
	}()

	fmt.Println("mv2ios is open in your web browser. If it did not open, go to:")
	fmt.Println(" ", url)
	if len(lanURLs) > 0 {
		fmt.Println("From another computer on your network, go to one of:")
		for _, u := range lanURLs {
			fmt.Println(" ", u)
		}
		fmt.Println("Anyone with this address can use mv2ios on this computer. Only share it on a network you trust.")
	}
	fmt.Println("Keep this window open while you use mv2ios. Close it (or press Ctrl+C) to quit.")
	if os.Getenv("MV2IOS_NO_BROWSER") != "" {
		// Leave it to the user.
	} else if err := openBrowser(url); err != nil {
		fmt.Println("Could not open the browser:", err)
	}
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Do not exit while a step is still writing to a backup.
	s.running.Wait()
	return nil
}

// guard refuses requests that do not come from the page this process opened:
// the Host must be one of our own addresses (no DNS rebinding), and the secret
// must be in the address or the cookie the page was given.
func (s *server) guard(hosts map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[strings.ToLower(r.Host)] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		got := r.URL.Query().Get("t")
		if c, err := r.Cookie(cookieName(r)); err == nil && got == "" {
			got = c.Value
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "Open mv2ios from the address it printed when it started.", http.StatusForbidden)
			return
		}
		// Browsers send Origin on cross-site POSTs; refuse any that is not ours.
		if o := r.Header.Get("Origin"); o != "" && !strings.EqualFold(o, "http://"+r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// cookieName includes the port, because browsers share cookies between ports
// and a second mv2ios would otherwise sign the first one's page out.
func cookieName(r *http.Request) string {
	_, port, _ := net.SplitHostPort(r.Host)
	return "mv2ios" + port
}

// lanIPs lists the addresses other computers can reach us on: ip itself, or
// every non-loopback interface address when ip is 0.0.0.0 or ::.
func lanIPs(ip net.IP) []string {
	if !ip.IsUnspecified() {
		return []string{ip.String()}
	}
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range ifaces {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() {
			continue
		}
		// A server on 0.0.0.0 only takes IPv4; on :: it takes both.
		if n.IP.To4() == nil && ip.To4() != nil {
			continue
		}
		out = append(out, n.IP.String())
	}
	return out
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName(r), Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
	w.Write(indexHTML)
}

// broadcast records ev and sends it to every open page.
func (s *server) broadcast(ev event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != "" {
		ev.Job = s.job
	}
	s.publish(ev)
}

// publish is broadcast with s.mu already held.
func (s *server) publish(ev event) {
	s.history = append(s.history, ev)
	if len(s.history) > 2000 {
		s.history = s.history[len(s.history)-1000:]
	}
	for ch := range s.subs {
		select {
		case ch <- ev:
		default: // a stalled page misses lines rather than stalling the job
			if ev.Kind == "log" {
				continue
			}
			// It must still learn that the step ended: make room.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (s *server) logf(format string, args ...any) {
	s.broadcast(event{Kind: "log", Text: fmt.Sprintf(format, args...)})
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	ch := make(chan event, 256)
	s.mu.Lock()
	past := append([]event(nil), s.history...)
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()

	send := func(ev event) {
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	for _, ev := range past {
		send(ev)
	}
	flusher.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case ev := <-ch:
			send(ev)
			flusher.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// start runs fn as the one job allowed at a time.
func (s *server) start(w http.ResponseWriter, name string, fn func(ctx context.Context) (any, error)) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		http.Error(w, "mv2ios is quitting.", http.StatusServiceUnavailable)
		return
	}
	if s.job != "" {
		s.mu.Unlock()
		http.Error(w, "Another step is still running.", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.job, s.cancel, s.history = name, cancel, nil
	s.running.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.running.Done()
		result, err := fn(ctx)
		cancel()
		end := event{Kind: "done", Job: name, Data: result}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = errors.New("stopped")
			}
			end = event{Kind: "error", Job: name, Text: err.Error()}
		}
		// Free the slot before the page hears the step ended, or the state it
		// then fetches can still say the step is running.
		s.mu.Lock()
		defer s.mu.Unlock()
		s.job, s.cancel = "", nil
		s.publish(end)
	}()
	w.WriteHeader(http.StatusAccepted)
}

func (s *server) cancelJob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(v)
}

// defaultArchive is ./mv2ios-archive when it already exists (as the command
// line uses), otherwise a folder in Documents.
func defaultArchive() string {
	if st, err := os.Stat("mv2ios-archive"); err == nil && st.IsDir() {
		if abs, err := filepath.Abs("mv2ios-archive"); err == nil {
			return abs
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "mv2ios-archive"
	}
	if st, err := os.Stat(filepath.Join(home, "Documents")); err == nil && st.IsDir() {
		return filepath.Join(home, "Documents", "mv2ios-archive")
	}
	return filepath.Join(home, "mv2ios-archive")
}

func countConversations(dir string) int {
	return len(archive.ConversationFiles(dir))
}

type backupJSON struct {
	Path       string `json:"path"`
	Device     string `json:"device"`
	IOS        string `json:"ios"`
	LastBackup string `json:"lastBackup"`
	Encrypted  bool   `json:"encrypted"`
	CanUndo    bool   `json:"canUndo"`
}

func isLoopback(remoteAddr string) bool {
	host, _, _ := net.SplitHostPort(remoteAddr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	archiveDir := r.URL.Query().Get("archive")
	if archiveDir == "" {
		archiveDir = defaultArchive()
	}
	_, err := os.Stat(s.cfg.SessionPath)
	list := iosbackup.List(iosbackup.DefaultDirs())
	backups := make([]backupJSON, 0, len(list))
	for _, b := range list {
		_, undoErr := iosbackup.LatestUndo(s.cfg.UndoRoot, b.Path)
		backups = append(backups, backupJSON{
			Path: b.Path, Device: b.DeviceName, IOS: b.ProductVersion,
			LastBackup: b.LastBackup.Local().Format("2 Jan 2006, 15:04"),
			Encrypted:  b.Encrypted, CanUndo: undoErr == nil,
		})
	}
	s.mu.Lock()
	job := s.job
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"version":       s.cfg.Version,
		"paired":        err == nil,
		"sessionPath":   s.cfg.SessionPath,
		"archive":       archiveDir,
		"conversations": countConversations(archiveDir),
		"backups":       backups,
		"backupDirs":    iosbackup.DefaultDirs(),
		"job":           job,
		"donateURL":     DonateURL,
		"cookieURL":     gmessages.CookieURL,
		"closeHint":     gmessages.CloseBrowserHint(),
		// Another computer's traffic, sign-in cookies included, is plain HTTP.
		"insecure": !isLoopback(r.RemoteAddr),
	})
}

func (s *server) pair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string `json:"method"` // browser, qr, paste
		Pasted string `json:"pasted"`
	}
	if err := readJSON(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.start(w, "pair", func(ctx context.Context) (any, error) {
		if req.Method == "qr" {
			s.logf("Waiting for the phone to scan the code.")
			return nil, gmessages.Pair(ctx, s.cfg.SessionPath, func(code string) {
				c, err := qr.Encode(code, qr.L)
				if err != nil {
					s.logf("Could not draw the QR code: %v", err)
					return
				}
				c.Scale = 8
				s.broadcast(event{Kind: "qr", Text: "data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG())})
			})
		}
		var cookies map[string]string
		var botGuardToken string
		var err error
		if req.Method == "paste" {
			cookies, err = gmessages.ParseCookies(req.Pasted)
		} else {
			s.logf("A browser window is opening. Sign in with the Google account used by Google Messages on the phone.")
			s.logf("When the Google Messages page has loaded, %s to continue.", gmessages.CloseBrowserHint())
			cookies, botGuardToken, err = gmessages.BrowserCookies(ctx)
			if err != nil && ctx.Err() == nil {
				s.broadcast(event{Kind: "paste", Text: err.Error()})
				return nil, fmt.Errorf("the browser sign-in did not work (%v). Copy the sign-in by hand instead", err)
			}
		}
		if err != nil {
			return nil, err
		}
		s.logf("Contacting your phone. Keep it unlocked with Google Messages open.")
		return nil, gmessages.PairGoogle(ctx, s.cfg.SessionPath, cookies, botGuardToken, func(emoji string) {
			s.broadcast(event{Kind: "emoji", Text: emoji})
		})
	})
}

func (s *server) export(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Archive       string `json:"archive"`
		RefreshList   bool   `json:"refreshList"`
		RetryPreviews bool   `json:"retryPreviews"`
		Update        bool   `json:"update"`
	}
	if err := readJSON(w, r, &req); err != nil || req.Archive == "" {
		http.Error(w, "choose a folder to save to", http.StatusBadRequest)
		return
	}
	s.start(w, "export", func(ctx context.Context) (any, error) {
		s.logf("Connecting. Keep the Android phone unlocked and online until this finishes.")
		client, err := gmessages.Open(ctx, s.cfg.SessionPath)
		if err != nil {
			return nil, err
		}
		defer client.Close()
		s.logf("Connected.")
		stats, err := client.Export(ctx, req.Archive, gmessages.ExportOptions{
			RefreshList: req.RefreshList, RetryPreviews: req.RetryPreviews, Update: req.Update, Parallel: 3,
		}, s.logf)
		switch {
		case errors.Is(err, gmessages.ErrListIncomplete):
			return stats, fmt.Errorf("%w. Nothing was exported. Unlock the phone, open Google Messages, and try again", err)
		case errors.Is(err, gmessages.ErrSignedOut):
			return stats, errors.New("Google stopped accepting this computer's sign-in. Pair again, then export again; finished conversations are kept")
		case errors.Is(err, context.Canceled):
			return stats, errors.New("stopped before finishing; export again to continue where it left off")
		}
		return stats, err
	})
}

func (s *server) inject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Archive string `json:"archive"`
		Backup  string `json:"backup"`
		Write   bool   `json:"write"`
	}
	if err := readJSON(w, r, &req); err != nil || req.Backup == "" || req.Archive == "" {
		http.Error(w, "choose a backup", http.StatusBadRequest)
		return
	}
	s.start(w, "inject", func(ctx context.Context) (any, error) {
		s.logf("Backup: %s", req.Backup)
		res, err := iosbackup.Inject(req.Backup, req.Archive, iosbackup.Options{DryRun: !req.Write, UndoRoot: s.cfg.UndoRoot, Logf: s.logf})
		// The page needs to know what was checked, not what is selected now.
		return struct {
			iosbackup.Result
			Backup, Archive string
		}{res, req.Backup, req.Archive}, err
	})
}

func (s *server) verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Archive string `json:"archive"`
		Backup  string `json:"backup"`
	}
	if err := readJSON(w, r, &req); err != nil || req.Backup == "" || req.Archive == "" {
		http.Error(w, "choose a backup", http.StatusBadRequest)
		return
	}
	s.start(w, "verify", func(ctx context.Context) (any, error) {
		s.logf("Checking %s against %s", req.Backup, req.Archive)
		res, err := iosbackup.Verify(req.Backup, req.Archive, iosbackup.VerifyOptions{})
		if err != nil {
			return nil, err
		}
		for _, addr := range res.SelfAddresses {
			s.logf("Treating %s as you.", addr)
		}
		// Send only the conversations worth showing; the full list can be large.
		var shown []iosbackup.ConvReport
		for _, c := range res.Conversations {
			if c.Problems() > 0 {
				shown = append(shown, c)
			}
		}
		sort.SliceStable(shown, func(i, j int) bool { return shown[i].Problems() > shown[j].Problems() })
		res.Conversations = shown
		return res, nil
	})
}

func (s *server) undo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Backup string `json:"backup"`
	}
	if err := readJSON(w, r, &req); err != nil || req.Backup == "" {
		http.Error(w, "choose a backup", http.StatusBadRequest)
		return
	}
	s.start(w, "undo", func(ctx context.Context) (any, error) {
		latest, err := iosbackup.LatestUndo(s.cfg.UndoRoot, req.Backup)
		if err != nil {
			return nil, err
		}
		if err := iosbackup.Undo(latest); err != nil {
			return nil, err
		}
		s.logf("Restored the original backup files in %s", req.Backup)
		return nil, nil
	})
}

func (s *server) unpair(w http.ResponseWriter, r *http.Request) {
	s.start(w, "unpair", func(ctx context.Context) (any, error) {
		return nil, gmessages.Unpair(ctx, s.cfg.SessionPath, s.logf)
	})
}

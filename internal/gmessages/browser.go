package gmessages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

const messagesHost = "messages.google.com"

// findBrowser locates a Chromium-based browser, the only kind that exposes
// the DevTools protocol used to read the sign-in cookies.
func findBrowser() (string, error) {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")} {
			if root == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(root, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			)
		}
	case "darwin":
		for _, app := range []string{"Google Chrome", "Microsoft Edge", "Brave Browser", "Chromium"} {
			candidates = append(candidates, filepath.Join("/Applications", app+".app", "Contents", "MacOS", app))
		}
	default:
		for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "brave-browser"} {
			if p, err := exec.LookPath(name); err == nil {
				candidates = append(candidates, p)
			}
		}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", errors.New("could not find Chrome, Edge or Brave on this computer")
}

// CloseBrowserHint tells the user how to end the sign-in browser. On macOS an
// app usually keeps running after its window is closed.
func CloseBrowserHint() string {
	if runtime.GOOS == "darwin" {
		return "quit the browser (Cmd+Q)"
	}
	return "close that window"
}

// snapName returns the snap a browser command runs, or "". Snaps have a private
// /tmp, so a profile there is invisible to us and never gets deleted.
func snapName(browser string) string {
	name := filepath.Base(browser)
	if strings.HasPrefix(browser, "/snap/bin/") {
		return name
	}
	if real, err := filepath.EvalSymlinks(browser); err == nil && filepath.Base(real) == "snap" {
		return name
	}
	// Ubuntu's chromium-browser is a script that starts the snap.
	if f, err := os.Open(browser); err == nil {
		defer f.Close()
		head := make([]byte, 4096)
		n, _ := f.Read(head)
		if strings.HasPrefix(string(head[:n]), "#!") && strings.Contains(string(head[:n]), "/snap/bin/chromium") {
			return "chromium"
		}
	}
	return ""
}

// newProfile makes the throwaway profile folder where the browser can see it.
func newProfile(browser string) (string, error) {
	parent := "" // the system temp folder
	if name := snapName(browser); name != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		parent = filepath.Join(home, "snap", name, "common")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", err
		}
	}
	return os.MkdirTemp(parent, "mv2ios-browser-")
}

type browserCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

type browserBotGuard struct {
	Token string `json:"botguard_token"`
}

// pickCookies selects the cookies a request to messages.google.com would
// carry. Several Google sites set a cookie with the same name (OSID
// especially), so the most specific matching domain wins.
func pickCookies(all []browserCookie) map[string]string {
	out := map[string]string{}
	specificity := map[string]int{}
	for _, c := range all {
		domain := strings.TrimPrefix(c.Domain, ".")
		if domain != messagesHost && !strings.HasSuffix(messagesHost, "."+domain) {
			continue
		}
		if len(domain) > specificity[c.Name] {
			specificity[c.Name] = len(domain)
			out[c.Name] = c.Value
		}
	}
	return out
}

func hasRequired(cookies map[string]string) bool {
	for _, name := range requiredCookies {
		if cookies[name] == "" {
			return false
		}
	}
	return true
}

// devToolsURL waits for the browser to report where its DevTools endpoint
// is, and returns the port and the WS path of the browser target.
func devToolsURL(ctx context.Context, profile string) (port, path string, err error) {
	portFile := filepath.Join(profile, "DevToolsActivePort")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		// The file holds the port on the first line and the path on the second.
		if data, err := os.ReadFile(portFile); err == nil {
			if lines := strings.Fields(string(data)); len(lines) == 2 {
				return lines[0], lines[1], nil
			}
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return "", "", errors.New("the browser started but did not open its control channel")
}

// pageSocketURL finds the WebSocket of a page target over the browser's HTTP
// DevTools endpoint. Page.* and Runtime.* commands only exist on a page
// target, not on the browser target.
func pageSocketURL(ctx context.Context, port string) (string, error) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://127.0.0.1:" + port + "/json/list")
		if err == nil {
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			decErr := json.NewDecoder(resp.Body).Decode(&targets)
			resp.Body.Close()
			if decErr == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return "", errors.New("the browser has no page target to attach to")
}

type devTools struct {
	conn *websocket.Conn
	next int
}

func (d *devTools) call(ctx context.Context, method string, params any, result any) error {
	d.next++
	req, _ := json.Marshal(map[string]any{"id": d.next, "method": method, "params": params})
	if err := d.conn.Write(ctx, websocket.MessageText, req); err != nil {
		return err
	}
	for {
		_, data, err := d.conn.Read(ctx)
		if err != nil {
			return err
		}
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		// Anything without our ID is an unrelated browser event.
		if json.Unmarshal(data, &resp) != nil || resp.ID != d.next {
			continue
		}
		if resp.Error != nil {
			return fmt.Errorf("%s: %s", method, resp.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(resp.Result, result)
	}
}

type browserProcess struct {
	cmd    *exec.Cmd
	exited chan struct{}
}

func startBrowser(path string, args ...string) (*browserProcess, error) {
	cmd := exec.Command(path, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start browser: %w", err)
	}
	b := &browserProcess{cmd: cmd, exited: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(b.exited)
	}()
	return b, nil
}

func (b *browserProcess) stop() {
	b.cmd.Process.Kill()
	<-b.exited
}

// readProfileCookies relaunches the browser on an existing profile and
// reads its cookies and BotGuard token over the DevTools protocol. Google
// refuses sign-in in a browser that has this protocol switched on, which is
// why it is only switched on after the user has signed in and closed the
// window. The window is shown rather than hidden: Google's anti-bot service
// rejects attestations minted by a headless browser, so the token has to
// come from a real browser fingerprint.
func readProfileCookies(ctx context.Context, browser, profile string) (map[string]string, string, error) {
	// A stale port file from an earlier launch would point at a dead browser.
	os.Remove(filepath.Join(profile, "DevToolsActivePort"))
	b, err := startBrowser(browser,
		"--remote-debugging-port=0",
		"--user-data-dir="+profile,
		"--no-first-run",
		"--no-default-browser-check",
		"about:blank",
	)
	if err != nil {
		return nil, "", err
	}
	defer b.stop()
	port, browserPath, err := devToolsURL(ctx, profile)
	if err != nil {
		return nil, "", err
	}

	// The browser target carries Storage.* and Browser.*; page targets carry
	// Page.* and Runtime.*. Cookies must be read from the browser target, and
	// the BotGuard extraction needs the page the sign-in landed on.
	browserConn, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+port+browserPath, nil)
	if err != nil {
		return nil, "", fmt.Errorf("connect to browser: %w", err)
	}
	defer browserConn.CloseNow()
	browserConn.SetReadLimit(32 << 20)
	bdt := &devTools{conn: browserConn}
	var result struct {
		Cookies []browserCookie `json:"cookies"`
	}
	if err := bdt.call(ctx, "Storage.getCookies", nil, &result); err != nil {
		return nil, "", fmt.Errorf("read cookies from browser: %w", err)
	}

	pageURL, err := pageSocketURL(ctx, port)
	if err != nil {
		return nil, "", err
	}
	pageConn, _, err := websocket.Dial(ctx, pageURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("connect to browser page: %w", err)
	}
	defer pageConn.CloseNow()
	pageConn.SetReadLimit(32 << 20)
	dt := &devTools{conn: pageConn}
	if err := dt.call(ctx, "Page.enable", nil, nil); err != nil {
		return nil, "", err
	}
	if err := dt.call(ctx, "Runtime.enable", nil, nil); err != nil {
		return nil, "", err
	}
	if err := dt.call(ctx, "Page.navigate", map[string]string{"url": CookieURL}, nil); err != nil {
		return nil, "", fmt.Errorf("open Google Messages in temporary browser: %w", err)
	}
	// Wait for the signed-in Messages config page to load before evaluating
	// the same BotGuard extractor used by the mautrix bridge.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var evaluated struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		err := dt.call(ctx, "Runtime.evaluate", map[string]any{
			"expression":    "location.hostname === 'messages.google.com' && location.pathname === '/web/config'",
			"returnByValue": true,
		}, &evaluated)
		if err == nil && evaluated.Result.Value {
			var tokenResult struct {
				Result struct {
					Value struct {
						BotguardToken string `json:"botguard_token"`
					} `json:"value"`
				} `json:"result"`
			}
			if err := dt.call(ctx, "Runtime.evaluate", map[string]any{
				"expression":    libgm.BotGuardExtractJS,
				"awaitPromise":  true,
				"returnByValue": true,
			}, &tokenResult); err != nil {
				return nil, "", fmt.Errorf("generate BotGuard token: %w", err)
			}
			if tokenResult.Result.Value.BotguardToken == "" {
				return nil, "", errors.New("Google did not provide a BotGuard token for this browser")
			}
			if l := logger(); l.GetLevel() == zerolog.DebugLevel {
				l.Debug().Int("bytes", len(tokenResult.Result.Value.BotguardToken)).Msg("extracted BotGuard token")
			}
			bdt.call(ctx, "Browser.close", nil, nil)
			return pickCookies(result.Cookies), tokenResult.Result.Value.BotguardToken, nil
		}
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, "", errors.New("Google Messages did not finish loading in the temporary browser")
}

// BrowserCookies opens an ordinary browser window on Google's sign-in page,
// waits for the user to sign in and close it, then reads the resulting
// cookies and the BotGuard token Google Messages generated for this browser.
// The window uses a throwaway profile that is deleted afterwards, so nothing
// is left signed in.
func BrowserCookies(ctx context.Context) (map[string]string, string, error) {
	browser, err := findBrowser()
	if err != nil {
		return nil, "", err
	}
	profile, err := newProfile(browser)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		// The browser can hold files open for a moment after it exits.
		for i := 0; i < 10 && os.RemoveAll(profile) != nil; i++ {
			time.Sleep(300 * time.Millisecond)
		}
	}()

	window, err := startBrowser(browser,
		"--user-data-dir="+profile,
		"--no-first-run",
		"--no-default-browser-check",
		CookieURL,
	)
	if err != nil {
		return nil, "", err
	}
	select {
	case <-window.exited:
	case <-ctx.Done():
		window.stop()
		return nil, "", ctx.Err()
	}

	cookies, botGuardToken, err := readProfileCookies(ctx, browser, profile)
	if err != nil {
		return nil, "", err
	}
	if !hasRequired(cookies) {
		return nil, "", fmt.Errorf("the browser was closed before sign-in finished; "+
			"%s only once the Google Messages page has loaded", CloseBrowserHint())
	}
	return cookies, botGuardToken, nil
}

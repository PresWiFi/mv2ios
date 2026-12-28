// Command mv2ios moves Google Messages history, including RCS and group
// chats, into the Messages app on an iPhone.
package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/mdp/qrterminal/v3"

	"github.com/preswifi/mv2ios/internal/gmessages"
	"github.com/preswifi/mv2ios/internal/gui"
	"github.com/preswifi/mv2ios/internal/iosbackup"
)

const usage = `mv2ios moves your Android message history, including RCS and group chats,
into the Messages app on an iPhone.

Run "mv2ios" with no step, or "mv2ios gui", to use it from a window instead.
Add "-listen 0.0.0.0:8080" to gui to open it from other computers on your network.

Steps, in order:

  mv2ios pair       Link this computer to Google Messages on the Android phone
  mv2ios export     Download every conversation and attachment to this computer
  mv2ios backups    List the iPhone backups found on this computer
  mv2ios inject     Add the downloaded conversations to an iPhone backup
  mv2ios verify     Check a backup against the export, message by message
  mv2ios undo       Put a backup back the way it was before inject
  mv2ios unpair     Remove this computer from the Android phone's paired devices

Run "mv2ios <step> -h" for the options of a step.
`

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func configDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "mv2ios")
}

func sessionPath() string { return filepath.Join(configDir(), "session.json") }
func undoRoot() string    { return filepath.Join(configDir(), "undo") }

func logf(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// The first Ctrl+C asks the step to stop; a second one quits outright, for
	// prompts and steps that cannot be interrupted.
	context.AfterFunc(ctx, stop)
	// Closing the terminal or a plain kill must not cut off a write either. A
	// closing terminal can signal twice, so these stay caught.
	quit := []os.Signal{syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // leave nohup working
		quit = append(quit, syscall.SIGHUP)
	}
	ctx, stopQuit := signal.NotifyContext(ctx, quit...)
	defer stopQuit()
	if runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, windowsNotice)
	}
	if len(os.Args) < 2 {
		// Started by double-clicking, most likely: open the window.
		if err := runGUI(ctx, nil); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "pair":
		err = pair(ctx, args)
	case "export":
		err = export(ctx, args)
	case "unpair":
		err = unpair(ctx, args)
	case "backups":
		err = backups(args)
	case "inject":
		err = inject(args)
	case "verify":
		err = verify(args)
	case "undo":
		err = undo(args)
	case "gui":
		err = runGUI(ctx, args)
	case "version", "-version", "--version":
		fmt.Println("mv2ios", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown step %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// parseFlags parses a step's options and refuses anything left over, which
// would otherwise be ignored along with every option after it.
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; run \"mv2ios %s -h\" for the options", fs.Arg(0), fs.Name())
	}
	return nil
}

func pair(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	qr := fs.Bool("qr", false, "pair by scanning a QR code instead of through your Google account")
	cookieFile := fs.String("cookies", "", "read the Google sign-in cookies from this file instead of opening a browser")
	paste := fs.Bool("paste", false, "paste the Google sign-in cookies instead of opening a browser")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	var err error
	if *qr {
		err = pairQR(ctx)
	} else {
		err = pairGoogle(ctx, *cookieFile, *paste)
	}
	if err != nil {
		return err
	}
	fmt.Println("Paired. Next: mv2ios export")
	return nil
}

func pairQR(ctx context.Context) error {
	fmt.Println("On the Android phone open Google Messages, tap your profile picture,")
	fmt.Println("choose \"Device pairing\", then \"QR code scanner\", and scan this code:")
	return gmessages.Pair(ctx, sessionPath(), func(qr string) {
		fmt.Println()
		qrterminal.GenerateHalfBlock(qr, qrterminal.L, os.Stdout)
	})
}

const pasteHelp = `
  1. Open a private window (Incognito in Chrome, InPrivate in Edge) and go to:
     %s
     Sign in with the Google account used by Google Messages on the phone.
     A private window matters: a normal window keeps using the sign-in and
     Google soon cancels the copy mv2ios holds.
  2. Once the page has loaded, press F12, open the Network tab, and press F5.
  3. Right-click the request named "config", choose Copy > Copy as cURL (bash).

Close the private window after copying, WITHOUT signing out.
Paste what you copied here, then press Enter on an empty line:
`

func pastedCookies(ctx context.Context) (map[string]string, error) {
	fmt.Printf(pasteHelp, gmessages.CookieURL)
	defer unlimitedLineInput()()
	// Read on the side, so that Ctrl+C is noticed while waiting for input.
	type input struct {
		text []byte
		err  error
	}
	read := make(chan input, 1)
	go func() {
		// A cURL command spans several lines, so read until a blank one.
		var text []byte
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
		for scanner.Scan() && strings.TrimSpace(scanner.Text()) != "" {
			text = append(append(text, scanner.Bytes()...), '\n')
		}
		read <- input{text, scanner.Err()}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case in := <-read:
		if in.err != nil {
			return nil, in.err
		}
		return gmessages.ParseCookies(string(in.text))
	}
}

func pairGoogle(ctx context.Context, cookieFile string, paste bool) error {
	fmt.Println("Google Messages on your phone pairs through your Google account.")
	fmt.Printf("The sign-in is saved only on this computer, in %s,\nand \"mv2ios unpair\" deletes it.\n\n", sessionPath())

	var cookies map[string]string
	var botGuardToken string
	var err error
	switch {
	case cookieFile != "":
		var text []byte
		if text, err = os.ReadFile(cookieFile); err == nil {
			cookies, err = gmessages.ParseCookies(string(text))
		}
	case paste:
		cookies, err = pastedCookies(ctx)
	default:
		fmt.Println("A browser window is opening. Sign in with the Google account used by")
		fmt.Println("Google Messages on the phone. When the Google Messages page has loaded,")
		fmt.Println(strings.ToUpper(gmessages.CloseBrowserHint()), "to continue.")
		if cookies, botGuardToken, err = gmessages.BrowserCookies(ctx); err != nil && ctx.Err() == nil {
			fmt.Printf("\nThe browser sign-in did not work (%v).\nFalling back to copying the sign-in by hand.\n", err)
			cookies, err = pastedCookies(ctx)
		}
	}
	if err != nil {
		return err
	}
	fmt.Println("\nContacting your phone. Keep it unlocked with Google Messages open.")
	return gmessages.PairGoogle(ctx, sessionPath(), cookies, botGuardToken, func(emoji string) {
		fmt.Printf("\nYour phone is showing three emoji. Tap this one:  %s\n", emoji)
	})
}

func export(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	out := fs.String("out", "mv2ios-archive", "folder to save conversations and attachments in")
	refresh := fs.Bool("refresh-list", false, "fetch the conversation list from the phone again instead of reusing the saved one")
	listOnly := fs.Bool("list-only", false, "only fetch the conversation list, then stop")
	parallel := fs.Int("parallel", 3, "how many conversations to export at the same time")
	retryPreviews := fs.Bool("retry-previews", false, "export again the saved conversations that have photos saved only as previews")
	update := fs.Bool("update", false, "export the saved conversations again to pick up new messages")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	fmt.Println("Connecting. Keep the Android phone unlocked and online until this finishes.")
	client, err := gmessages.Open(ctx, sessionPath())
	if err != nil {
		return err
	}
	defer client.Close()
	fmt.Println("Connected.")
	stats, err := client.Export(ctx, *out, gmessages.ExportOptions{RefreshList: *refresh, ListOnly: *listOnly, RetryPreviews: *retryPreviews, Update: *update, Parallel: *parallel}, logf)
	if errors.Is(err, gmessages.ErrListIncomplete) {
		return fmt.Errorf("%w.\nNothing was exported, so no conversations are left behind unnoticed. Unlock the phone,\nopen Google Messages, and run export again", err)
	}
	if *listOnly {
		return err
	}
	fmt.Printf("\nSaved %d conversations (%d messages, %d attachments) to %s\n",
		stats.Conversations, stats.Messages, stats.Media, *out)
	if stats.Skipped > 0 {
		fmt.Printf("%d conversations were already saved by an earlier run and were left alone.\nPass -update to pick up new messages in them.\n", stats.Skipped)
	}
	if stats.Previews > 0 {
		fmt.Printf("%d attachments were only available as small previews; the phone did not send the originals.\n", stats.Previews)
		fmt.Println("Run \"mv2ios export -retry-previews\" to ask for them again.")
	}
	if stats.MediaFailed > 0 {
		fmt.Printf("%d attachments could not be downloaded; their messages were saved without them.\nRun export again to retry them.\n", stats.MediaFailed)
	}
	if len(stats.Partial) > 0 {
		fmt.Printf("%d conversations stopped early when the phone did not answer; their oldest messages may be missing: %q\nRun export again to retry them.\n", len(stats.Partial), stats.Partial)
	}
	if len(stats.Failed) > 0 {
		fmt.Printf("%d conversations failed and were NOT saved: %q\nRun export again to retry them.\n", len(stats.Failed), stats.Failed)
	}
	if errors.Is(err, gmessages.ErrSignedOut) {
		return errors.New("Google stopped accepting this computer's sign-in.\n" +
			"Run \"mv2ios pair -paste\" again, then run export again; finished conversations are kept")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("stopped before finishing; run export again to continue where it left off")
	}
	return err
}

func unpair(ctx context.Context, args []string) error {
	if err := parseFlags(flag.NewFlagSet("unpair", flag.ExitOnError), args); err != nil {
		return err
	}
	if err := gmessages.Unpair(ctx, sessionPath(), logf); err != nil {
		return err
	}
	fmt.Println("Unpaired.")
	return nil
}

func backups(args []string) error {
	if err := parseFlags(flag.NewFlagSet("backups", flag.ExitOnError), args); err != nil {
		return err
	}
	dirs := iosbackup.DefaultDirs()
	list := iosbackup.List(dirs)
	if len(list) == 0 {
		return fmt.Errorf("no iPhone backups found in %q; pass the backup folder to inject with -backup", dirs)
	}
	for _, b := range list {
		note := ""
		if b.Encrypted {
			note = "  (encrypted: not supported yet)"
		}
		fmt.Printf("%s  iOS %s  %s%s\n    %s\n", b.DeviceName, b.ProductVersion, b.LastBackup.Local().Format("2006-01-02 15:04"), note, b.Path)
	}
	return nil
}

// pickBackup uses the given folder, or the only backup on this computer.
func pickBackup(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	list := iosbackup.List(iosbackup.DefaultDirs())
	switch len(list) {
	case 0:
		return "", errors.New("no iPhone backups found; pass the backup folder with -backup")
	case 1:
		return list[0].Path, nil
	}
	return "", errors.New("more than one iPhone backup found; run \"mv2ios backups\" and pass one with -backup")
}

func inject(args []string) error {
	fs := flag.NewFlagSet("inject", flag.ExitOnError)
	backup := fs.String("backup", "", "iPhone backup folder (default: the only backup on this computer)")
	archiveDir := fs.String("archive", "mv2ios-archive", "folder written by export")
	write := fs.Bool("write", false, "actually change the backup; without this, only report what would change")
	me := fs.String("me", "", meHelp)
	noAttachments := fs.Bool("no-attachments", false, "leave out pictures, videos and other attachments")
	limit := fs.Int("limit", 0, "import at most this many conversations (0 means all)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	dir, err := pickBackup(*backup)
	if err != nil {
		return err
	}
	fmt.Println("Backup:", dir)
	res, err := iosbackup.Inject(dir, *archiveDir, iosbackup.Options{
		DryRun:        !*write,
		UndoRoot:      undoRoot(),
		SelfAddresses: splitList(*me),
		NoAttachments: *noAttachments,
		Limit:         *limit,
		Logf:          logf,
	})
	if err != nil {
		return err
	}
	verb := "Would add"
	if *write {
		verb = "Added"
	}
	fmt.Printf("\n%s %d messages and %d attachments across %d conversations (%d of them new threads).\n",
		verb, res.Messages, res.Attachments, res.Conversations, res.NewChats)
	fmt.Printf("%d messages were already on the iPhone and were skipped.\n", res.Duplicates)
	if res.Repaired > 0 {
		fmt.Printf("%d messages from an earlier import had blank bubbles and were fixed.\n", res.Repaired)
	}
	if res.Moved > 0 {
		fmt.Printf("%d messages from an earlier import were in the wrong chat or had the wrong sender and were moved.\n", res.Moved)
	}
	if res.Completed > 0 {
		fmt.Printf("%d messages from an earlier import were given attachments they did not have.\n", res.Completed)
	}
	if res.RemovedChats > 0 {
		fmt.Printf("%d group chats from an earlier import were left empty by that and removed.\n", res.RemovedChats)
	}
	if res.MissingAttachments > 0 {
		fmt.Printf("%d attachments were missing from the archive and were left out.\n", res.MissingAttachments)
	}
	if res.SkippedConversations > 0 {
		fmt.Printf("%d conversations had no messages or no usable phone number and were skipped.\n", res.SkippedConversations)
	}
	if res.OverLimit > 0 {
		fmt.Printf("%d conversations were left out because of -limit.\n", res.OverLimit)
	}
	switch {
	case !*write:
		fmt.Println("\nNothing was changed. Run again with -write to modify the backup.")
	case res.UndoDir != "":
		fmt.Println("\nThe backup is ready. Restore it to the iPhone with Finder (Mac) or idevicebackup2 (Linux).")
		fmt.Println("To put the backup back as it was: mv2ios undo -backup", dir)
	}
	return nil
}

const windowsNotice = `Windows is not supported right now. In testing, Apple Devices on Windows could
not restore a backup changed by mv2ios, while the same backup restored fine from
a Mac. Use a Mac or Linux for the whole process.`

const meHelp = "extra phone numbers or email addresses that are yours, separated by commas (your own number and email addresses under your name are found automatically)"

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func verify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	backup := fs.String("backup", "", "iPhone backup folder (default: the only backup on this computer)")
	archiveDir := fs.String("archive", "mv2ios-archive", "folder written by export")
	me := fs.String("me", "", meHelp)
	all := fs.Bool("all", false, "list every conversation, not only the ones with problems")
	csvPath := fs.String("csv", "", "also write a row per conversation to this CSV file")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	dir, err := pickBackup(*backup)
	if err != nil {
		return err
	}
	fmt.Println("Backup: ", dir)
	fmt.Println("Archive:", *archiveDir)
	res, err := iosbackup.Verify(dir, *archiveDir, iosbackup.VerifyOptions{SelfAddresses: splitList(*me)})
	if err != nil {
		return err
	}
	for _, addr := range res.SelfAddresses {
		fmt.Printf("Treating %s as you.\n", addr)
	}
	t := res.Totals
	fmt.Printf("\n%d messages should be on the iPhone.\n", t.Expected)
	fmt.Printf("  %7d imported and in the right place\n", t.Imported)
	fmt.Printf("  %7d were already on the iPhone\n", t.AlreadyThere)
	for _, line := range []struct {
		n    int
		what string
	}{
		{t.Missing, "missing"},
		{t.WrongChat, "in the wrong conversation"},
		{t.WrongDirection, "shown as received when you sent them, or the other way round"},
		{t.WrongSender, "shown as sent by the wrong person in a group"},
		{t.BlankBubble, "show as blank bubbles"},
		{t.MissingAttachments, "attachments missing from the backup"},
	} {
		if line.n > 0 {
			fmt.Printf("  %7d %s\n", line.n, line.what)
		}
	}
	if t.UnknownSender > 0 {
		fmt.Printf("\n%d group messages came from someone no longer listed in their group;\nthey show as sent by another member.\n", t.UnknownSender)
	}

	var shown []iosbackup.ConvReport
	skipped := 0
	for _, r := range res.Conversations {
		if r.Skipped != "" {
			skipped++
		}
		if *all || r.Problems() > 0 {
			shown = append(shown, r)
		}
	}
	sort.SliceStable(shown, func(i, j int) bool { return shown[i].Problems() > shown[j].Problems() })
	if len(shown) > 0 {
		fmt.Printf("\n%-32s %5s %7s %7s %7s %7s %7s %7s\n", "Conversation", "Group", "Expect", "OK", "Missing", "Chat", "Sender", "Other")
		for _, r := range shown {
			group := ""
			if r.Group {
				group = fmt.Sprint(r.Members + 1)
			}
			fmt.Printf("%-32s %5s %7d %7d %7d %7d %7d %7d\n", clip(convLabel(r), 32), group, r.Expected, r.Imported+r.AlreadyThere,
				r.Missing, r.WrongChat, r.WrongDirection+r.WrongSender, r.BlankBubble+r.MissingAttachments)
		}
		fmt.Println("\nGroup = people in the chat including you. Sender = wrong direction or wrong group member.")
		fmt.Println("Other = blank bubbles and missing attachments.")
	}
	if skipped > 0 {
		fmt.Printf("\n%d conversations are not imported (no messages, or no one but you in them).\n", skipped)
	}
	if *csvPath != "" {
		if err := writeVerifyCSV(*csvPath, res); err != nil {
			return err
		}
		fmt.Println("Wrote", *csvPath)
	}
	if len(res.ManifestProblems) > 0 {
		fmt.Println("\nThe backup's file list does not match its files, so do not restore it:")
		for _, p := range res.ManifestProblems {
			fmt.Println("  " + p)
		}
	}
	problems := t.Problems() + len(res.ManifestProblems)
	if problems == 0 {
		fmt.Println("\nEverything in the export is on the iPhone as it should be.")
		return nil
	}
	if t.WrongChat+t.WrongDirection+t.WrongSender+t.BlankBubble > 0 {
		fmt.Println("\nRunning inject again fixes messages from an earlier import that are in the wrong place or blank.")
	}
	return fmt.Errorf("%d problems found", problems)
}

func convLabel(r iosbackup.ConvReport) string {
	if r.Name != "" {
		return r.Name
	}
	return "(conversation " + r.ID + ")"
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func writeVerifyCSV(path string, res iosbackup.VerifyResult) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	w.Write([]string{"id", "name", "group", "members", "expected", "imported", "already_there", "missing", "wrong_chat",
		"wrong_direction", "wrong_sender", "blank_bubble", "missing_attachments", "from_self_entry", "unknown_sender", "dropped", "skipped"})
	for _, r := range res.Conversations {
		w.Write([]string{r.ID, r.Name, strconv.FormatBool(r.Group), strconv.Itoa(r.Members), strconv.Itoa(r.Expected), strconv.Itoa(r.Imported),
			strconv.Itoa(r.AlreadyThere), strconv.Itoa(r.Missing), strconv.Itoa(r.WrongChat), strconv.Itoa(r.WrongDirection),
			strconv.Itoa(r.WrongSender), strconv.Itoa(r.BlankBubble), strconv.Itoa(r.MissingAttachments), strconv.Itoa(r.FromSelfEntry),
			strconv.Itoa(r.UnknownSender), strings.Join(r.Dropped, " "), r.Skipped})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func undo(args []string) error {
	fs := flag.NewFlagSet("undo", flag.ExitOnError)
	backup := fs.String("backup", "", "iPhone backup folder (default: the only backup on this computer)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	dir, err := pickBackup(*backup)
	if err != nil {
		return err
	}
	latest, err := iosbackup.LatestUndo(undoRoot(), dir)
	if err != nil {
		return err
	}
	if err := iosbackup.Undo(latest); err != nil {
		return err
	}
	fmt.Println("Restored the original backup files in", dir)
	return nil
}

func runGUI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("gui", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "address and port to serve the page on; use 0.0.0.0:8080 to open it from other computers on your network")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	return gui.Run(ctx, gui.Config{Version: version, SessionPath: sessionPath(), UndoRoot: undoRoot(), Listen: *listen})
}

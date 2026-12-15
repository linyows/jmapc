// Command driver is the jmapc side of the end-to-end tests. Each subcommand
// makes one call through the runtime or the generated client and prints what
// came back as JSON, which the probe workflows compare with what the server
// says over a path that does not go through jmapc.
//
// It reads the server and the account from the environment:
//
//	JMAPC_E2E_SESSION_URL  the session URL, such as http://localhost:18080/.well-known/jmap
//	JMAPC_E2E_USER         the account to log in as
//	JMAPC_E2E_PASSWORD     its password
//
// Usage:
//
//	driver session
//	driver verify
//	driver find-emails -subject <phrase>
//	driver import-email -subject <subject> [-attachment <name> -data <content>]
//	driver find-attachments -subject <phrase>
//	driver blob -data <content> -from <offset> -length <octets>
//	driver state
//	driver changes -since <state> -max <changes>
//	driver watch -since <state> -subject <phrase>
//	driver receive -url <url> -listen <addr> -cert <file> -key <file>
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/linyows/jmapc"
	"github.com/linyows/jmapc/e2e/client"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "driver:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("no subcommand given")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := newClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "session":
		return session(ctx, c)
	case "verify":
		return verify(ctx, c)
	case "find-emails":
		fs := flag.NewFlagSet("find-emails", flag.ContinueOnError)
		subject := fs.String("subject", "", "phrase the subject contains")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return findEmails(ctx, c, *subject)
	case "import-email":
		fs := flag.NewFlagSet("import-email", flag.ContinueOnError)
		subject := fs.String("subject", "", "subject of the message to import")
		attachment := fs.String("attachment", "", "file name of a text attachment to add to the message")
		data := fs.String("data", "", "content of the attachment")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return importEmail(ctx, c, *subject, *attachment, *data)
	case "find-attachments":
		fs := flag.NewFlagSet("find-attachments", flag.ContinueOnError)
		subject := fs.String("subject", "", "phrase the subject contains")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return findAttachments(ctx, c, *subject)
	case "blob":
		fs := flag.NewFlagSet("blob", flag.ContinueOnError)
		data := fs.String("data", "", "content to upload")
		from := fs.Int64("from", 0, "first octet of the range to download")
		length := fs.Int64("length", 0, "octets in the range to download")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return blob(ctx, c, *data, *from, *length)
	case "state":
		return state(ctx, c)
	case "changes":
		fs := flag.NewFlagSet("changes", flag.ContinueOnError)
		since := fs.String("since", "", "state to read the changes since")
		max := fs.Uint("max", 0, "most changes to ask for in one request")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return changes(ctx, c, *since, *max)
	case "watch":
		fs := flag.NewFlagSet("watch", flag.ContinueOnError)
		since := fs.String("since", "", "state to watch from")
		subject := fs.String("subject", "", "phrase the subject of the email to wait for contains")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return watch(ctx, c, *since, *subject)
	case "receive":
		fs := flag.NewFlagSet("receive", flag.ContinueOnError)
		url := fs.String("url", "", "URL the server is to post to")
		listen := fs.String("listen", "", "address to serve https on")
		cert := fs.String("cert", "", "certificate to serve")
		key := fs.String("key", "", "key of the certificate")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return receive(ctx, c, *url, *listen, *cert, *key)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

// newClient builds a client for the account the environment names.
func newClient() (*jmapc.Client, error) {
	url, user, password := os.Getenv("JMAPC_E2E_SESSION_URL"), os.Getenv("JMAPC_E2E_USER"), os.Getenv("JMAPC_E2E_PASSWORD")
	if url == "" || user == "" || password == "" {
		return nil, errors.New("JMAPC_E2E_SESSION_URL, JMAPC_E2E_USER and JMAPC_E2E_PASSWORD must all be set")
	}
	return jmapc.New(url, jmapc.WithBasicAuth(user, password)), nil
}

// session prints the parts of the session a client depends on, as jmapc read
// them: the URLs after resolving them, the account it would use for mail, and
// the limits it would hold requests to.
func session(ctx context.Context, c *jmapc.Client) error {
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	mail, err := s.PrimaryAccountID(jmapc.CapabilityMail)
	if err != nil {
		return err
	}
	core, err := s.Core()
	if err != nil {
		return err
	}
	capabilities := make([]string, 0, len(s.Capabilities))
	for uri := range s.Capabilities {
		capabilities = append(capabilities, uri)
	}
	slices.Sort(capabilities)
	return emit(map[string]any{
		"username":          s.Username,
		"apiUrl":            s.APIURL,
		"downloadUrl":       s.DownloadURL,
		"uploadUrl":         s.UploadURL,
		"eventSourceUrl":    s.EventSourceURL,
		"mailAccountId":     mail,
		"capabilities":      capabilities,
		"maxCallsInRequest": core.MaxCallsInRequest,
		"maxObjectsInGet":   core.MaxObjectsInGet,
	})
}

// findEmails prints the emails whose subject contains a phrase, through the
// client generated from requests/FindEmailsBySubject.jmap.json.
func findEmails(ctx context.Context, c *jmapc.Client, subject string) error {
	if subject == "" {
		return errors.New("find-emails needs -subject")
	}
	resp, err := client.FindEmailsBySubject(ctx, c, client.FindEmailsBySubjectParams{Subject: subject})
	if err != nil {
		return err
	}
	emails := make([]map[string]any, 0, len(resp.List))
	for _, e := range resp.List {
		from := make([]string, 0, len(e.From))
		for _, a := range e.From {
			from = append(from, a.Email)
		}
		to := make([]string, 0, len(e.To))
		for _, a := range e.To {
			to = append(to, a.Email)
		}
		keywords := make([]string, 0, len(e.Keywords))
		for k, set := range e.Keywords {
			if set {
				keywords = append(keywords, k)
			}
		}
		slices.Sort(keywords)
		emails = append(emails, map[string]any{
			"id":         e.ID,
			"keywords":   keywords,
			"subject":    e.Subject,
			"from":       from,
			"to":         to,
			"mailboxes":  len(e.MailboxIDs),
			"receivedAt": e.ReceivedAt,
		})
	}
	return emit(map[string]any{"count": len(emails), "emails": emails})
}

// importEmail uploads a message and imports it into the inbox through the
// client generated from requests/ImportEmail.jmap.json, which flags it. Given
// an attachment, the message is multipart/mixed, with the text and the
// attachment as its two parts.
func importEmail(ctx context.Context, c *jmapc.Client, subject, attachment, data string) error {
	if subject == "" {
		return errors.New("import-email needs -subject")
	}
	if (attachment == "") != (data == "") {
		return errors.New("import-email needs -attachment and -data together")
	}
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	account, err := s.PrimaryAccountID(jmapc.CapabilityMail)
	if err != nil {
		return err
	}
	boxes, err := client.FindMailboxByRole(ctx, c, client.FindMailboxByRoleParams{Role: "inbox"})
	if err != nil {
		return err
	}
	if len(boxes.List) != 1 {
		return fmt.Errorf("found %d mailboxes with the inbox role, want 1", len(boxes.List))
	}
	inbox := boxes.List[0].ID

	header := []string{
		"From: jmapc <jmapc@example.test>",
		"To: " + s.Username,
		"Subject: " + subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + fmt.Sprint(time.Now().UnixNano()) + "@jmapc.example.test>",
		"MIME-Version: 1.0",
	}
	var body []string
	if attachment == "" {
		body = []string{
			"Content-Type: text/plain; charset=utf-8",
			"",
			"Imported through jmapc.",
		}
	} else {
		const boundary = "jmapc-e2e-boundary"
		body = []string{
			"Content-Type: multipart/mixed; boundary=" + boundary,
			"",
			"--" + boundary,
			"Content-Type: text/plain; charset=utf-8",
			"",
			"Imported through jmapc, with an attachment.",
			"--" + boundary,
			"Content-Type: text/plain; charset=utf-8",
			`Content-Disposition: attachment; filename="` + attachment + `"`,
			"",
			data,
			"--" + boundary + "--",
		}
	}
	message := strings.Join(append(append(header, body...), ""), "\r\n")
	uploaded, err := c.Upload(ctx, account, "message/rfc822", strings.NewReader(message))
	if err != nil {
		return err
	}
	resp, err := client.ImportEmail(ctx, c, client.ImportEmailParams{BlobID: uploaded.BlobID, MailboxID: inbox})
	if err != nil {
		return err
	}
	imported, ok := resp.Import.Created[client.ImportEmailImported]
	if !ok {
		return fmt.Errorf("the import reported no email created: %+v", resp.Import.NotCreated)
	}
	return emit(map[string]any{"id": imported.ID, "blobId": uploaded.BlobID, "mailboxId": inbox})
}

// findAttachments prints the attachments of the emails whose subject contains
// a phrase, through the client generated from
// requests/FindAttachments.jmap.json. The emails are a property set's, asked
// for with bodyProperties left out, so the attachments are the runtime's
// EmailBodyPart holding what the server returns by default.
func findAttachments(ctx context.Context, c *jmapc.Client, subject string) error {
	if subject == "" {
		return errors.New("find-attachments needs -subject")
	}
	resp, err := client.FindAttachments(ctx, c, client.FindAttachmentsParams{Subject: subject})
	if err != nil {
		return err
	}
	emails := make([]map[string]any, 0, len(resp.List))
	for _, e := range resp.List {
		attachments := make([]map[string]any, 0, len(e.Attachments))
		for _, a := range e.Attachments {
			attachments = append(attachments, map[string]any{
				"partId":      a.PartID,
				"blobId":      a.BlobID,
				"size":        a.Size,
				"name":        a.Name,
				"type":        a.Type,
				"disposition": a.Disposition,
			})
		}
		emails = append(emails, map[string]any{
			"id":            e.ID,
			"subject":       e.Subject,
			"hasAttachment": e.HasAttachment,
			"attachments":   attachments,
		})
	}
	return emit(map[string]any{"count": len(emails), "emails": emails})
}

// blob uploads data, then downloads the whole of it and a range of it, and
// prints all three so that the workflow can download them again directly.
//
// JMAP does not define ranges on the download endpoint, and a server that
// ignores one answers with the whole blob, which jmapc refuses to return. The
// refusal is printed as rangeIgnored, as IsRangeIgnored reports it, rather than
// failing the command, so that the workflow can check it against what the
// server does with the same range.
func blob(ctx context.Context, c *jmapc.Client, data string, from, length int64) error {
	if data == "" || length <= 0 {
		return errors.New("blob needs -data and a -length above zero")
	}
	s, err := c.Session(ctx)
	if err != nil {
		return err
	}
	account, err := s.PrimaryAccountID(jmapc.CapabilityMail)
	if err != nil {
		return err
	}
	uploaded, err := c.Upload(ctx, account, "text/plain", strings.NewReader(data))
	if err != nil {
		return err
	}
	whole, err := download(ctx, c, account, uploaded.BlobID, nil)
	if err != nil {
		return err
	}
	out := map[string]any{
		"accountId": account,
		"blobId":    uploaded.BlobID,
		"size":      uploaded.Size,
		"whole":     whole.content,
	}
	part, err := download(ctx, c, account, uploaded.BlobID, &jmapc.DownloadOptions{From: from, Length: length})
	switch {
	case jmapc.IsRangeIgnored(err):
		out["rangeIgnored"] = true
	case err != nil:
		return err
	case part.Range == nil:
		return errors.New("the ranged download reported no range")
	default:
		out["part"] = part.content
		out["rangeFrom"] = part.Range.From
		out["rangeTo"] = part.Range.To
		out["rangeTotal"] = part.Range.Total
	}
	return emit(out)
}

// downloaded is a blob read to the end.
type downloaded struct {
	content string
	Range   *jmapc.BlobRange
}

func download(ctx context.Context, c *jmapc.Client, account, id jmapc.ID, opts *jmapc.DownloadOptions) (*downloaded, error) {
	b, err := c.Download(ctx, account, id, opts)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	content, err := io.ReadAll(b)
	if err != nil {
		return nil, err
	}
	return &downloaded{content: string(content), Range: b.Range}, nil
}

// state prints the current state of the emails in the account, through the
// client generated from requests/CurrentEmailState.jmap.json.
func state(ctx context.Context, c *jmapc.Client) error {
	resp, err := client.CurrentEmailState(ctx, c)
	if err != nil {
		return err
	}
	return emit(map[string]any{"state": resp.State.State})
}

// changes follows Email/changes from since until the server reports no more,
// asking for at most max changes each time, through the client generated from
// requests/SyncEmails.jmap.json. It prints the subjects of the emails created
// and how many requests it took, which is more than one where the server had
// more changes than max.
func changes(ctx context.Context, c *jmapc.Client, since string, max uint) error {
	if since == "" || max == 0 {
		return errors.New("changes needs -since and a -max above zero")
	}
	var subjects []string
	requests := 0
	for {
		resp, err := client.SyncEmails(ctx, c, client.SyncEmailsParams{SinceState: since, MaxChanges: jmapc.UnsignedInt(max)})
		if err != nil {
			return err
		}
		requests++
		for _, e := range resp.Created.List {
			if e.Subject != nil {
				subjects = append(subjects, *e.Subject)
			}
		}
		since = resp.Changes.NewState
		if !resp.Changes.HasMoreChanges {
			break
		}
	}
	slices.Sort(subjects)
	return emit(map[string]any{"requests": requests, "created": subjects, "newState": since})
}

// errFound stops the watch once the email it waits for has arrived.
var errFound = errors.New("found")

// watch follows pushes from since, through the Watch function generated from
// requests/SyncEmails.jmap.json, until an email whose subject contains the
// phrase is created, and prints it. Watch runs the request once as soon as the
// event stream is open, to catch up, and "following pushes" goes to stderr
// then, so that whatever creates the email can wait until the push would reach
// this side. stdout is left to the email alone.
//
// The command is bounded by the context: if no push brings the email, it
// fails rather than waiting for ever.
func watch(ctx context.Context, c *jmapc.Client, since, subject string) error {
	if since == "" || subject == "" {
		return errors.New("watch needs -since and -subject")
	}
	runs := 0
	var found map[string]any
	err := client.SyncEmailsWatch(ctx, c, client.SyncEmailsParams{SinceState: since, MaxChanges: 50}, func(ctx context.Context, r *client.SyncEmailsResult) error {
		runs++
		if runs == 1 {
			fmt.Fprintln(os.Stderr, "following pushes")
		}
		for _, e := range r.Created.List {
			if e.Subject != nil && strings.Contains(*e.Subject, subject) {
				found = map[string]any{"id": e.ID, "subject": *e.Subject, "runs": runs}
				return errFound
			}
		}
		return nil
	})
	if !errors.Is(err, errFound) {
		if err == nil {
			err = errors.New("the watch ended without the email")
		}
		return err
	}
	return emit(found)
}

// verify checks every request in e2e/requests against the session, through the
// Verify function generated for them, and prints each problem it reports with
// the request it is about.
func verify(ctx context.Context, c *jmapc.Client) error {
	problems := []map[string]string{}
	err := client.Verify(ctx, c)
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			var v *jmapc.VerifyError
			if !errors.As(e, &v) {
				return fmt.Errorf("the generated Verify reported %T: %w", e, e)
			}
			problems = append(problems, map[string]string{"request": v.Request, "error": v.Error()})
		}
	} else if err != nil {
		return err
	}
	return emit(map[string]any{"problems": problems})
}

// receive serves a PushReceiver over https at listen, keeps a subscription to
// url, and ends once a change to the account's email is pushed, which removes
// the subscription. It writes a line of JSON for each step of the
// subscription and each state change; the one for "verified" says that
// whatever changes the email can go ahead, since the change would be pushed.
func receive(ctx context.Context, c *jmapc.Client, url, listen, cert, key string) error {
	if url == "" || listen == "" || cert == "" || key == "" {
		return errors.New("receive needs -url, -listen, -cert and -key")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	line := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = emit(v)
	}
	pushed := false
	r := jmapc.NewPushReceiver(c, jmapc.PushReceiverOptions{
		URL:            url,
		DeviceClientID: "jmapc-e2e",
		Types:          []string{"Email"},
		Lifetime:       time.Hour,
		VerifyTimeout:  20 * time.Second,
		OnEvent: func(e jmapc.PushEvent) {
			// The workflow waits for "event":"verified", as encoding/json
			// writes it, before it delivers anything, so this line keeps that
			// form.
			line(map[string]any{"event": e.Kind, "id": e.SubscriptionID})
		},
		OnStateChange: func(_ context.Context, change *jmapc.StateChange) {
			line(map[string]any{"stateChange": change.Changed})
			for _, types := range change.Changed {
				if _, ok := types["Email"]; ok {
					mu.Lock()
					pushed = true
					mu.Unlock()
					cancel()
				}
			}
		},
	})
	// Listening starts before Run, so that the verification the server posts
	// as soon as the subscription exists finds something to answer it.
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(ln, cert, key) }()
	err = r.Run(ctx)
	// Run ends from within OnStateChange, while the push that ended it is
	// still being answered, so the server is shut down gracefully, letting
	// that answer go out, rather than closed.
	stop, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	_ = srv.Shutdown(stop)
	if serveErr := <-served; !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	mu.Lock()
	defer mu.Unlock()
	// Run returns only with an error, and the context's where it was told to
	// stop: cancelled once the push came, or past its deadline, which may
	// come first by a hair even where the push did arrive.
	stopped := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if pushed && stopped {
		return nil
	}
	if stopped {
		err = errors.New("the receiver stopped before a change to the email was pushed")
	}
	return err
}

// emit writes v to stdout as one line of JSON.
func emit(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

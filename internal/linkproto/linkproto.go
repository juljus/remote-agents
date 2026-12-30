// Package linkproto is the request/response protocol between box-side shims
// and the laptop link daemon. Shims talk to the box relay over a unix socket,
// one JSON request line and one JSON response line per connection; the relay
// multiplexes requests to the laptop over the link's ssh session.
package linkproto

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"remote-agents/internal/jsonline"
)

// MaxMessage bounds one request or response; clipboard images are the largest payload.
const MaxMessage = 64 << 20

// The laptop writes a heartbeat line to the box's link holder every
// HeartbeatInterval; the holder unpublishes the socket after HeartbeatTimeout
// without one.
const (
	HeartbeatInterval = 2 * time.Second
	HeartbeatTimeout  = 6 * time.Second
)

// ApprovalTimeout is how long the laptop waits for the user to approve a
// write of the box's, and as long for its turn while another prompt is up;
// a request that may need approval may wait MaxApprovalWait.
const (
	ApprovalTimeout = 10 * time.Minute
	MaxApprovalWait = 2 * ApprovalTimeout
)

var (
	// ErrLinkDown means the laptop socket is not reachable from the box.
	ErrLinkDown = errors.New("laptop link is down")
	// ErrNoTerminal means no laptop terminal is registered for the hook's session.
	ErrNoTerminal = errors.New("no laptop terminal registered for this session")
	// ErrNotTaken means cmux did not take the hook, though it might later.
	ErrNotTaken = errors.New("cmux did not take the hook")
	// ErrRefused means the laptop will not do what was asked, however often it is asked.
	ErrRefused = errors.New("refused")
	// ErrSuperseded is a refusal of a write-back from a box file the laptop
	// file no longer follows, if it ever did: the box's record of it is stale.
	ErrSuperseded = errors.New("superseded")
)

type OpenURLRequest struct {
	URL string `json:"url"`
}

type ClipboardReadRequest struct {
	MIME string `json:"mime"`
}

type ClipboardWriteRequest struct {
	MIME string `json:"mime"`
	Data []byte `json:"data"`
}

type HookRequest struct {
	Session string   `json:"session"`
	Argv    []string `json:"argv"`
	Stdin   []byte   `json:"stdin"`
}

type HookResult struct {
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// WriteBackRequest asks the laptop to take the box's copy, at BoxPath, of the
// file pasted into Session from the laptop's Origin.
type WriteBackRequest struct {
	Session string `json:"session"`
	Origin  string `json:"origin"`
	BoxPath string `json:"box_path"`
}

// WriteBackResult says where the laptop put the content it fetched and what
// it holds: Outcome is written (over the origin), unchanged (the origin held
// it already) or conflict (beside the origin, which changed on the laptop).
type WriteBackResult struct {
	Outcome string `json:"outcome"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
}

// LaptopSaveRequest asks the laptop to save the box file at BoxPath to Dest,
// a path on the laptop or empty for ~/Downloads.
type LaptopSaveRequest struct {
	Session string `json:"session,omitempty"`
	BoxPath string `json:"box_path"`
	Dest    string `json:"dest,omitempty"`
}

// LaptopSaveResult says where a laptop save went and what it holds: beside
// the file it was saved to before, when the user changed that since.
// Following is the laptop file that follows the box file from then on, as a
// save from a session makes it, but for a file pasted into it, which follows
// its copy.
type LaptopSaveResult struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Following string `json:"following,omitempty"`
}

// NoticeRequest asks the wrapper showing Session to show Text on its bottom row.
type NoticeRequest struct {
	Session string `json:"session"`
	Text    string `json:"text"`
}

// Request holds exactly one operation.
type Request struct {
	OpenURL          *OpenURLRequest        `json:"open_url,omitempty"`
	ClipboardTargets *struct{}              `json:"clipboard_targets,omitempty"`
	ClipboardRead    *ClipboardReadRequest  `json:"clipboard_read,omitempty"`
	ClipboardWrite   *ClipboardWriteRequest `json:"clipboard_write,omitempty"`
	Hook             *HookRequest           `json:"hook,omitempty"`
	WriteBack        *WriteBackRequest      `json:"write_back,omitempty"`
	LaptopSave       *LaptopSaveRequest     `json:"laptop_save,omitempty"`
	Notice           *NoticeRequest         `json:"notice,omitempty"`
}

func (r Request) Validate() error {
	n := 0
	for _, set := range []bool{r.OpenURL != nil, r.ClipboardTargets != nil, r.ClipboardRead != nil, r.ClipboardWrite != nil, r.Hook != nil, r.WriteBack != nil, r.LaptopSave != nil, r.Notice != nil} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("request must carry exactly one operation, got %d", n)
	}
	return nil
}

type errorCode string

const (
	codeFailed     errorCode = "failed"
	codeNoTerminal errorCode = "no_terminal"
	codeLinkDown   errorCode = "link_down"
	codeNotTaken   errorCode = "not_taken"
	codeRefused    errorCode = "refused"
	codeSuperseded errorCode = "superseded"
)

type Response struct {
	Error      string            `json:"error,omitempty"`
	ErrorCode  errorCode         `json:"error_code,omitempty"`
	Targets    []string          `json:"targets,omitempty"`
	Data       []byte            `json:"data,omitempty"`
	Hook       *HookResult       `json:"hook,omitempty"`
	WriteBack  *WriteBackResult  `json:"write_back,omitempty"`
	LaptopSave *LaptopSaveResult `json:"laptop_save,omitempty"`
}

// Err is the failure the response carries, mapped back to the sentinel errors.
func (r Response) Err() error {
	switch r.ErrorCode {
	case "":
		return nil
	case codeNoTerminal:
		return fmt.Errorf("%w: %s", ErrNoTerminal, r.Error)
	case codeLinkDown:
		return fmt.Errorf("%w: %s", ErrLinkDown, r.Error)
	case codeNotTaken:
		return fmt.Errorf("%w: %s", ErrNotTaken, r.Error)
	case codeRefused:
		return refusal{"laptop: " + r.Error}
	case codeSuperseded:
		return superseded{"laptop: " + r.Error}
	}
	return fmt.Errorf("laptop: %s", r.Error)
}

type Handler interface {
	OpenURL(ctx context.Context, url string) error
	ClipboardTargets(ctx context.Context) ([]string, error)
	ClipboardRead(ctx context.Context, mime string) ([]byte, error)
	ClipboardWrite(ctx context.Context, mime string, data []byte) error
	Hook(ctx context.Context, req HookRequest) (HookResult, error)
	WriteBack(ctx context.Context, req WriteBackRequest) (WriteBackResult, error)
	LaptopSave(ctx context.Context, req LaptopSaveRequest) (LaptopSaveResult, error)
}

func dispatch(ctx context.Context, h Handler, req Request) Response {
	var resp Response
	var err error
	switch {
	case req.OpenURL != nil:
		err = h.OpenURL(ctx, req.OpenURL.URL)
	case req.ClipboardTargets != nil:
		resp.Targets, err = h.ClipboardTargets(ctx)
	case req.ClipboardRead != nil:
		resp.Data, err = h.ClipboardRead(ctx, req.ClipboardRead.MIME)
	case req.ClipboardWrite != nil:
		err = h.ClipboardWrite(ctx, req.ClipboardWrite.MIME, req.ClipboardWrite.Data)
	case req.Hook != nil:
		var res HookResult
		res, err = h.Hook(ctx, *req.Hook)
		resp.Hook = &res
	case req.WriteBack != nil:
		var res WriteBackResult
		res, err = h.WriteBack(ctx, *req.WriteBack)
		resp.WriteBack = &res
	case req.LaptopSave != nil:
		var res LaptopSaveResult
		res, err = h.LaptopSave(ctx, *req.LaptopSave)
		resp.LaptopSave = &res
	case req.Notice != nil:
		err = errors.New("notices are for session wrappers, not the link daemon")
	}
	if err != nil {
		return Failure(err)
	}
	return resp
}

// refusal is ErrRefused worded by whoever refused.
type refusal struct{ text string }

func (r refusal) Error() string { return r.text }
func (r refusal) Unwrap() error { return ErrRefused }

// Refusal makes err, which says why, a refusal the box sees as one.
func Refusal(err error) error { return refusal{err.Error()} }

// superseded is ErrSuperseded, a refusal, worded by whoever refused.
type superseded struct{ text string }

func (s superseded) Error() string   { return s.text }
func (s superseded) Unwrap() []error { return []error{ErrSuperseded, ErrRefused} }

// Superseded makes err, which says why, a superseded refusal the box sees as one.
func Superseded(err error) error { return superseded{err.Error()} }

// Failure is the response that carries err; ErrNoTerminal, ErrNotTaken,
// ErrSuperseded and ErrRefused keep their codes.
func Failure(err error) Response {
	code := codeFailed
	switch {
	case errors.Is(err, ErrNoTerminal):
		code = codeNoTerminal
	case errors.Is(err, ErrNotTaken):
		code = codeNotTaken
	case errors.Is(err, ErrSuperseded):
		code = codeSuperseded
	case errors.Is(err, ErrRefused):
		code = codeRefused
	}
	return Response{Error: err.Error(), ErrorCode: code}
}

type Client struct {
	Socket      string
	DialTimeout time.Duration
}

func (c Client) call(ctx context.Context, req Request) (Response, error) {
	dialer := net.Dialer{Timeout: c.DialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return Response{}, fmt.Errorf("%w: %v", ErrLinkDown, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := jsonline.Write(conn, req); err != nil {
		return Response{}, err
	}
	resp, err := jsonline.Read[Response](bufio.NewReader(conn), MaxMessage)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		// The relay closes shim connections when the link goes away.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Response{}, fmt.Errorf("%w: relay closed the connection", ErrLinkDown)
		}
		return Response{}, fmt.Errorf("reading response: %w", err)
	}
	if err := resp.Err(); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func (c Client) OpenURL(ctx context.Context, url string) error {
	_, err := c.call(ctx, Request{OpenURL: &OpenURLRequest{URL: url}})
	return err
}

func (c Client) ClipboardTargets(ctx context.Context) ([]string, error) {
	resp, err := c.call(ctx, Request{ClipboardTargets: &struct{}{}})
	return resp.Targets, err
}

func (c Client) ClipboardRead(ctx context.Context, mime string) ([]byte, error) {
	resp, err := c.call(ctx, Request{ClipboardRead: &ClipboardReadRequest{MIME: mime}})
	return resp.Data, err
}

func (c Client) ClipboardWrite(ctx context.Context, mime string, data []byte) error {
	_, err := c.call(ctx, Request{ClipboardWrite: &ClipboardWriteRequest{MIME: mime, Data: data}})
	return err
}

func (c Client) Hook(ctx context.Context, req HookRequest) (HookResult, error) {
	resp, err := c.call(ctx, Request{Hook: &req})
	if err != nil {
		return HookResult{}, err
	}
	if resp.Hook == nil {
		return HookResult{}, errors.New("laptop: hook response without result")
	}
	return *resp.Hook, nil
}

func (c Client) WriteBack(ctx context.Context, req WriteBackRequest) (WriteBackResult, error) {
	resp, err := c.call(ctx, Request{WriteBack: &req})
	if err != nil {
		return WriteBackResult{}, err
	}
	if resp.WriteBack == nil {
		return WriteBackResult{}, errors.New("laptop: write-back response without result")
	}
	return *resp.WriteBack, nil
}

func (c Client) LaptopSave(ctx context.Context, req LaptopSaveRequest) (LaptopSaveResult, error) {
	resp, err := c.call(ctx, Request{LaptopSave: &req})
	if err != nil {
		return LaptopSaveResult{}, err
	}
	if resp.LaptopSave == nil {
		return LaptopSaveResult{}, errors.New("laptop: save response without result")
	}
	return *resp.LaptopSave, nil
}

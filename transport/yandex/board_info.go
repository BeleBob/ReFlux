package yandex

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"net/http"
	"time"
)

// A whiteboard's index, asked for without a WebSocket, an account or any
// cookies: the plain POST the browser itself makes when it opens a board.
//
// It tells a reader whether the board exists at all - which the transport
// cannot: getWhiteboardInfo swallows the server's error and returns an empty
// map, so "no such board" and "a board with nothing on it" look the same.
//
// It does not return the text objects a board holds: those come over the
// WebSocket subscription (see docs/reflux/BULLETIN.md). This call answers
// "is the board there, and which slide is it on".
var (
	ErrNoBoard   = errors.New("yandex boards: no such board")
	ErrBoardInfo = errors.New("yandex boards: unexpected answer")
)

// BoardInfo is what the index says about a whiteboard.
type BoardInfo struct {
	// Slides are the board's dashboards, the first one being the one a guest
	// lands on.
	Slides []string
	// Current is the dashboard the owner is on now, when the server says.
	Current string
	// WSHost is the socket server to subscribe to for the objects.
	WSHost string
}

// boardBase is the index's host. boardsBase is a constant shared with the
// transport; this one is a variable so a test can point the reader at its own
// server without touching the transport's behaviour.
var boardBase = boardsBase

// boardRequest is the transport's apiRequest pointed at boardBase.
func boardRequest(hash, action string, content interface{}) *http.Request {
	raw, _ := json.Marshal(content)
	body, _ := json.Marshal(map[string]string{
		"action":  action,
		"content": base64.StdEncoding.EncodeToString(raw),
	})
	req, _ := http.NewRequest("POST", "https://"+boardBase+"/api", bytes.NewReader(body))
	req.Header.Set("User-Agent", boardsUA)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("Referer", "https://"+boardBase+"/guest/?hash="+hash)
	req.Header.Set("Origin", "https://"+boardBase)
	return req
}

// WhiteboardInfo asks the board's index for hash.
func WhiteboardInfo(hash string, timeout time.Duration) (BoardInfo, error) {
	if hash == "" {
		return BoardInfo{}, ErrNoBoard
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	// A board that needs guests answers "Access denied for unknown user" to a
	// bare POST: the index is readable only after the guest login the
	// transport already knows (GET the board, request-guest-token, cookies).
	tr := NewBoardsTransport("https://"+boardsBase+"/whiteboard/?hash="+hash, transport.DefaultConfig())
	if _, err := tr.authorize(hash, randomGuestName()); err != nil {
		return BoardInfo{}, fmt.Errorf("%w: %v", ErrNoBoard, err)
	}
	client := &http.Client{Jar: tr.jar(), Transport: carrierTransport(tr.network()), Timeout: timeout}
	req := boardRequest(hash, "get-whiteboard-info", map[string]string{"hash": hash})
	resp, err := client.Do(req)
	if err != nil {
		return BoardInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return BoardInfo{}, fmt.Errorf("%w: status %d", ErrBoardInfo, resp.StatusCode)
	}
	var body struct {
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
		Presentation *struct {
			Properties struct {
				CurrentSlide string `json:"current_slide"`
			} `json:"properties"`
			Items string `json:"items"`
		} `json:"presentation"`
		SocketServers []struct {
			IP string `json:"ip"`
		} `json:"socket_servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return BoardInfo{}, fmt.Errorf("%w: %v", ErrBoardInfo, err)
	}
	if body.Error != nil {
		// The server answers a wrong hash with HTTP 200 and
		// {"error":{"code":200,"description":"hash"}}.
		return BoardInfo{}, fmt.Errorf("%w: %s", ErrNoBoard, body.Error.Description)
	}
	if body.Presentation == nil {
		return BoardInfo{}, fmt.Errorf("%w: no presentation", ErrBoardInfo)
	}
	info := BoardInfo{Current: body.Presentation.Properties.CurrentSlide}
	if len(body.SocketServers) > 0 {
		info.WSHost = body.SocketServers[0].IP
	}
	if raw := body.Presentation.Items; raw != "" {
		if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil {
			var items []map[string]any
			if json.Unmarshal(decoded, &items) == nil {
				for _, item := range items {
					if h, _ := item["hash"].(string); h != "" {
						info.Slides = append(info.Slides, h)
					}
				}
			}
		}
	}
	if info.Current == "" && len(info.Slides) > 0 {
		info.Current = info.Slides[0]
	}
	return info, nil
}

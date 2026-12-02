package claudetest

import (
	"encoding/json"
	"fmt"
)

// WithWindowAsks is c, recorded before claudeacp asked claude for its
// window before each prompt's user message (get_context_usage,
// "summary"), with that ask and an answer put before each such message,
// so it replays to a claudeacp that asks. A prompt's message is a user
// message written to claude without a priority (a steer has one). Each
// ask is answered with the last get_context_usage answer before it in c,
// else with {}, which changes no window. A cassette recorded since needs
// none of it.
func WithWindowAsks(c *Cassette) *Cassette {
	out := *c
	out.Frames = nil
	asks := map[string]bool{}
	last := json.RawMessage(`{}`)
	n := 0
	for _, f := range c.Frames {
		h := readWindowHead(f)
		switch {
		case f.Dir == "in" && h.Type == "control_request" && h.Request.Subtype == "get_context_usage":
			asks[h.RequestID] = true
		case f.Dir == "out" && h.Type == "control_response" && asks[h.Response.RequestID] && len(h.Response.Response) > 0:
			last = h.Response.Response
		}
		if f.Dir != "in" || h.Type != "user" || h.Priority != "" {
			out.Frames = append(out.Frames, f)
			continue
		}
		n++
		id := fmt.Sprintf("window_ask_%d", n)
		ask := json.RawMessage(fmt.Sprintf(
			`{"type":"control_request","request_id":%q,"request":{"subtype":"get_context_usage","detail":"summary"}}`, id))
		answer := json.RawMessage(fmt.Sprintf(
			`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":%s}}`, id, last))
		out.Frames = append(out.Frames, Frame{Dir: "in", MS: f.MS, Frame: ask}, Frame{Dir: "out", MS: f.MS, Frame: answer}, f)
	}
	return &out
}

// windowHead is what WithWindowAsks reads of a frame.
type windowHead struct {
	Type      string `json:"type"`
	Priority  string `json:"priority"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype string `json:"subtype"`
	} `json:"request"`
	Response struct {
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
	} `json:"response"`
}

func readWindowHead(f Frame) windowHead {
	var h windowHead
	_ = json.Unmarshal(f.Frame, &h) // a frame of another shape reads as none
	return h
}

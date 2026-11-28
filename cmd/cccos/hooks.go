package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// Every claude that cccos runs gets these hooks via --settings. Each hook
// runs `cccos hook`, which forwards the event to the cockpit over the socket.
var hookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
	"Notification", "PermissionRequest", "Stop", "SessionEnd",
}

// hookSettings is the --settings JSON for agents run by cccos.
func hookSettings(cccos string) string {
	cmd := shellQuote(cccos) + " hook"
	entry := []map[string]any{{"hooks": []map[string]any{{"type": "command", "command": cmd, "timeout": 5}}}}
	hooks := map[string]any{}
	for _, e := range hookEvents {
		hooks[e] = entry
	}
	b, _ := json.Marshal(map[string]any{"hooks": hooks})
	return string(b)
}

type hookInput struct {
	SessionID        string `json:"session_id"`
	Event            string `json:"hook_event_name"`
	Message          string `json:"message"`
	NotificationType string `json:"notification_type"`
	ToolName         string `json:"tool_name"`
	Reason           string `json:"reason"`
}

// cmdHook is run by claude for each hook event. It must be fast and must
// never fail the agent, so errors are ignored and it always exits 0.
func cmdHook() error {
	b, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	var in hookInput
	if json.Unmarshal(b, &in) != nil || in.SessionID == "" {
		return nil
	}
	_ = callSocket("hook", in, nil, 2*time.Second)
	return nil
}

func init() {
	handlers["hook"] = func(c *rpcCtx, p json.RawMessage) (any, error) {
		var in hookInput
		if err := json.Unmarshal(p, &in); err != nil {
			return nil, err
		}
		if c.m == nil {
			return nil, errNeedTUI
		}
		c.m.onHook(in)
		c.m.deliver()
		return nil, nil
	}
}

// onHook maps hook events to live states.
func (m *model) onHook(in hookInput) {
	id := in.SessionID
	cur := m.stateOf(id).State
	switch in.Event {
	case "SessionStart":
		if cur == stStarting || cur == stStopped || (cur == stNeeds && strings.HasPrefix(m.stateOf(id).Msg, "trust")) {
			m.setLive(id, stIdle, "")
		}
	// no hook fires when you answer a permission prompt; the next tool or
	// prompt event is what moves the session out of "needs you"
	case "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure":
		if p, ok := m.panes[id]; ok && in.Event == "UserPromptSubmit" {
			p.typed = false // whatever was drafted got submitted
		}
		m.setLive(id, stWorking, "")
	case "PermissionRequest":
		msg := "wants permission"
		if in.ToolName != "" {
			msg += " for " + in.ToolName
		}
		m.setLive(id, stNeeds, msg)
	case "Notification":
		msg := strings.TrimSpace(in.Message)
		switch {
		case in.NotificationType == "permission_prompt",
			in.NotificationType == "elicitation_dialog",
			in.NotificationType == "elicitation_url_dialog",
			in.NotificationType == "agent_needs_input",
			in.NotificationType == "" && strings.Contains(strings.ToLower(msg), "permission"):
			m.setLive(id, stNeeds, msg)
		case in.NotificationType == "idle_prompt":
			if cur != stNeeds {
				m.setLive(id, stIdle, msg)
			}
		}
	case "Stop":
		m.setLive(id, stIdle, "")
	case "SessionEnd":
		m.setLive(id, stStopped, in.Reason)
	}
}

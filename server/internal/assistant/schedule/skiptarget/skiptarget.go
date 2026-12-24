// Package skiptarget names who a card that asks to send a message would send it to, for the notice that a scheduled run was
// skipped because its conversation still waits on that card.
//
//persona:layer library
package skiptarget

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

const targetRunes = 48

func outbound(ix proto.Interaction) bool {
	return ix.Kind == proto.IxPermission &&
		(ix.OutwardWrite || ix.ToolName == "message_send" || ix.EditableText != "" || len(ix.SenderOptions) > 0) &&
		!ix.Secret && !ix.Private && len(ix.Fields) == 0
}

var (
	prefixesOnce    sync.Once
	chatPrefixes    []string
	channelPrefixes []string
)

func loadPrefixes() ([]string, []string) {
	prefixesOnce.Do(func() {
		add := func(dst *[]string, s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				return
			}
			for _, cur := range *dst {
				if cur == s {
					return
				}
			}
			*dst = append(*dst, s)
		}
		for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
			confirm := i18n.T(lang, "assistant-outbound.send_confirm", i18n.Args{
				"channel":  "__CH__",
				"target":   "__TG__",
				"identity": "__ID__",
			})
			for _, line := range strings.Split(confirm, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.Contains(trimmed, "__TG__") {
					if pre, _, ok := strings.Cut(trimmed, "__TG__"); ok {
						add(&chatPrefixes, pre)
					}
				} else if strings.Contains(trimmed, "__CH__") {
					if pre, _, ok := strings.Cut(trimmed, "__CH__"); ok {
						add(&channelPrefixes, pre)
					}
				}
			}
		}
		for _, pre := range []string{"To:", "Recipient:", "Chat:"} {
			add(&chatPrefixes, pre)
		}
		add(&channelPrefixes, "Channel:")
	})
	return chatPrefixes, channelPrefixes
}

// Of is who the card's message goes to, clipped for one line; "" when ix does not ask to send one, or does not say.
func Of(ix proto.Interaction) string {
	if !outbound(ix) {
		return ""
	}
	chats, channels := loadPrefixes()
	var channelFallback string
	for _, raw := range strings.Split(ix.Summary, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		for _, pre := range chats {
			if rest, ok := strings.CutPrefix(line, pre); ok {
				if v := strings.TrimSpace(rest); v != "" {
					return textfmt.Clip(textfmt.OneLine(v), targetRunes)
				}
			}
		}
		if channelFallback == "" {
			for _, pre := range channels {
				if rest, ok := strings.CutPrefix(line, pre); ok {
					if v := strings.TrimSpace(rest); v != "" {
						channelFallback = v
					}
				}
			}
		}
	}
	if redacted := proto.RedactArgs(ix.ToolInput); redacted != "" {
		var m map[string]any
		if json.Unmarshal([]byte(redacted), &m) == nil {
			for _, key := range []string{"chat_name", "chat_title", "recipient_name", "recipient", "to", "target", "chat", "repo", "channel", "chat_id"} {
				v, ok := m[key]
				if !ok || v == nil {
					continue
				}
				switch x := v.(type) {
				case string:
					if s := strings.TrimSpace(x); s != "" {
						return textfmt.Clip(textfmt.OneLine(s), targetRunes)
					}
				case []any:
					var parts []string
					for _, elem := range x {
						if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
							parts = append(parts, strings.TrimSpace(s))
						}
					}
					if len(parts) > 0 {
						return textfmt.Clip(textfmt.OneLine(strings.Join(parts, ", ")), targetRunes)
					}
				}
			}
		}
	}
	if channelFallback != "" {
		return textfmt.Clip(textfmt.OneLine(channelFallback), targetRunes)
	}
	return ""
}

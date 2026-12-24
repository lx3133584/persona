package fleetview

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestResolutionText(t *testing.T) {
	yes, no := true, false
	q := proto.Interaction{Kind: proto.IxQuestion, Questions: []proto.Question{{Question: "a"}, {Question: "b"}}}
	for _, c := range []struct {
		ix   proto.Interaction
		r    proto.Resolution
		want string
	}{
		{q, proto.Resolution{Answers: map[string]string{"a": "1", "b": "2"}}, "已回答：1；2"},
		{proto.Interaction{Kind: proto.IxPlan}, proto.Resolution{Approve: &yes, Mode: "acceptEdits"}, "已批准，自动接受编辑"},
		{proto.Interaction{Kind: proto.IxPlan}, proto.Resolution{Approve: &no, Feedback: "拆小点"}, "已打回：拆小点"},
		{proto.Interaction{Kind: proto.IxPermission}, proto.Resolution{Allow: &yes, Always: true}, "已允许（本会话不再问）"},
		{proto.Interaction{Kind: proto.IxPermission}, proto.Resolution{Allow: &no}, "已拒绝"},
		{proto.Interaction{}, proto.Resolution{Dismiss: true}, "已忽略"},
		{proto.Interaction{Kind: proto.IxPermission}, proto.TakenBackBecause("收件人写错了"), "Agent 已撤回：收件人写错了"},
	} {
		if got := ResolutionText("", c.ix, c.r); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r, got, c.want)
		}
	}
}

func TestResolutionTextPermissionSenderAndEdit(t *testing.T) {
	yes, no := true, false
	botKey := proto.SenderKey("feishu:bot")
	userKey := proto.SenderKey("feishu:user")
	ixWithSenders := proto.Interaction{
		Kind:          proto.IxPermission,
		ToolName:      "message_send",
		DefaultSender: botKey,
		EditableText:  "original draft",
		SenderOptions: []proto.SenderOption{
			{Key: botKey, Label: "Team Bot", Identity: proto.OutboundIdentityBot},
			{Key: userKey, Label: "Owner Account", Identity: proto.OutboundIdentityUser},
		},
	}
	ixDisabledDefault := proto.Interaction{
		Kind:          proto.IxPermission,
		ToolName:      "message_send",
		DefaultSender: botKey,
		SenderOptions: []proto.SenderOption{
			{Key: botKey, Label: "Team Bot", Identity: proto.OutboundIdentityBot, Disabled: true, UnavailableReason: "not in chat"},
			{Key: userKey, Label: "Owner Account", Identity: proto.OutboundIdentityUser},
		},
	}
	ixEmptyLabel := proto.Interaction{
		Kind:     proto.IxPermission,
		ToolName: "message_send",
		SenderOptions: []proto.SenderOption{
			{Key: botKey, Label: "", Identity: proto.OutboundIdentityBot},
		},
	}

	cases := []struct {
		name string
		lang i18n.Lang
		ix   proto.Interaction
		r    proto.Resolution
		want string
	}{
		{
			name: "zh allow selected sender",
			lang: i18n.ZhHans,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &yes, SelectedSender: botKey},
			want: "已允许 · Team Bot",
		},
		{
			name: "en allow selected sender and edited",
			lang: i18n.En,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &yes, SelectedSender: userKey, EditedText: "updated draft"},
			want: "Allowed (edited) · Owner Account",
		},
		{
			name: "ja allow selected sender and edited",
			lang: i18n.Ja,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &yes, SelectedSender: userKey, EditedText: "updated draft"},
			want: "許可済み（編集済み） · Owner Account",
		},
		{
			name: "zh allow edited without sender options",
			lang: i18n.ZhHans,
			ix:   proto.Interaction{Kind: proto.IxPermission, ToolName: "message_send", EditableText: "draft"},
			r:    proto.Resolution{Allow: &yes, EditedText: "edited draft"},
			want: "已允许（已编辑）",
		},
		{
			name: "zh allow omits selected sender falls back to enabled default",
			lang: i18n.ZhHans,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &yes},
			want: "已允许 · Team Bot",
		},
		{
			name: "zh allow omits selected sender does not echo disabled default",
			lang: i18n.ZhHans,
			ix:   ixDisabledDefault,
			r:    proto.Resolution{Allow: &yes},
			want: "已允许",
		},
		{
			name: "en empty option label falls back to sender key",
			lang: i18n.En,
			ix:   ixEmptyLabel,
			r:    proto.Resolution{Allow: &yes, SelectedSender: botKey},
			want: "Allowed · feishu:bot",
		},
		{
			name: "en deny with reason never echoes sender",
			lang: i18n.En,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &no, Message: "use another channel"},
			want: "Denied: use another channel",
		},
		{
			name: "ja deny with reason",
			lang: i18n.Ja,
			ix:   ixWithSenders,
			r:    proto.Resolution{Allow: &no, Message: "言い直して"},
			want: "拒否：言い直して",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AnswerText(tc.lang, tc.ix, tc.r); got != tc.want {
				t.Fatalf("AnswerText(%q) = %q, want %q", tc.lang, got, tc.want)
			}
		})
	}
}

func TestInteractionTextIncludesSenderOptionsMetadata(t *testing.T) {
	ix := proto.Interaction{
		Kind:     proto.IxPermission,
		ToolName: "message_send",
		Summary:  "Send weekly update",
		SenderOptions: []proto.SenderOption{
			{
				Key:               "chat:bot",
				Label:             "Synthetic Bot",
				Detail:            "Project Channel",
				UnavailableReason: "Bot removed from channel",
				Hint:              "Replies as synthetic bot",
			},
		},
	}
	got := InteractionText(ix)
	for _, want := range []string{"Synthetic Bot", "Project Channel", "Bot removed from channel", "Replies as synthetic bot"} {
		if !strings.Contains(got, want) {
			t.Fatalf("InteractionText missing %q in %q", want, got)
		}
	}
}

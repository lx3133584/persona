package convbucket_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/sidebar/convbucket"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestClassifyPrecedenceAndAntiMisclassification(t *testing.T) {
	cases := []struct {
		name string
		in   convbucket.Input
		want proto.ListBucket
	}{
		{
			name: "ordinary user chat",
			in:   convbucket.NewInput("user", "Plan weekend trip"),
			want: proto.ListBucketUnset,
		},
		{
			name: "channel spawned extension lark_agent stay standard",
			in:   convbucket.NewInput("lark_agent", "0315 | 定时 | user-chosen title"),
			want: proto.ListBucketUnset,
		},
		{
			name: "explicit user origin ignores scheduled title prefix",
			in:   convbucket.NewInput("user", "0315 | 定时 | discuss cron"),
			want: proto.ListBucketUnset,
		},
		{
			name: "scheduled origin",
			in:   convbucket.NewInput("task", "0315 | 定时 | Daily digest"),
			want: proto.ListBucketScheduled,
		},
		{
			name: "background supervisor without origin",
			in:   convbucket.NewInput("", "").AsBackground(),
			want: proto.ListBucketScheduled,
		},
		{
			name: "inbox origin",
			in:   convbucket.NewInput("inbox", "0315 | 收件箱 | Follow up"),
			want: proto.ListBucketInbox,
		},
		{
			name: "pinned scheduled chat promotes to explicit standard",
			in:   convbucket.NewInput("task", "").AsPinned(),
			want: proto.ListBucketStandard,
		},
		{
			name: "main with inbox origin stays explicit standard",
			in:   convbucket.NewInput("inbox", "").AsMain(),
			want: proto.ListBucketStandard,
		},
		{
			name: "leader with task origin stays explicit standard",
			in:   convbucket.NewInput("task", "").AsLeader(),
			want: proto.ListBucketStandard,
		},
		{
			name: "pinned ordinary chat omits list_bucket",
			in:   convbucket.NewInput("user", "").AsPinned(),
			want: proto.ListBucketUnset,
		},
		{
			name: "legacy empty origin with inbox link",
			in:   convbucket.NewInput("", "").AsLegacyInbox(),
			want: proto.ListBucketInbox,
		},
		{
			name: "legacy empty origin with task run link",
			in:   convbucket.NewInput("", "").AsLegacyTask(),
			want: proto.ListBucketScheduled,
		},
		{
			name: "legacy empty origin with scheduled title",
			in:   convbucket.NewInput("", "0412 | 定时 | Morning check"),
			want: proto.ListBucketScheduled,
		},
		{
			name: "legacy empty origin with inbox title",
			in:   convbucket.NewInput("", "0412 | 收件箱 | Client note"),
			want: proto.ListBucketInbox,
		},
		{
			name: "legacy empty origin historical meeting title stays standard",
			in:   convbucket.NewInput("", "0412 | 会议 | Weekly sync"),
			want: proto.ListBucketUnset,
		},
		{
			name: "legacy empty origin freeform title with scheduled word stays standard",
			in:   convbucket.NewInput("", "讨论定时任务方案"),
			want: proto.ListBucketUnset,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := convbucket.Classify(tc.in); got != tc.want {
				t.Fatalf("Classify(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestEffectiveBucketRespectsExplicitStandardPromotion(t *testing.T) {
	pinnedTask := proto.Session{SessionID: "t1", Assistant: true, Origin: "task"}
	pinnedTask.SetListBucket(proto.ListBucketStandard)
	if convbucket.IsHiddenSession(pinnedTask) {
		t.Fatal("explicit ListBucketStandard must override Origin=task")
	}

	unpinnedTask := proto.Session{SessionID: "t2", Assistant: true, Origin: "task"}
	if !convbucket.IsHiddenSession(unpinnedTask) {
		t.Fatal("unset ListBucket with Origin=task must fall back to scheduled")
	}
}

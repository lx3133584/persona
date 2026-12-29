package models

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type receiptRaceStore struct {
	*platformtest.MemStore
	afterSave func()
}

func (st *receiptRaceStore) PutSetting(ctx context.Context, key string, value any) error {
	err := st.MemStore.PutSetting(ctx, key, value)
	if st.afterSave != nil {
		fn := st.afterSave
		st.afterSave = nil
		fn()
	}
	return err
}

func (st *receiptRaceStore) CompareSetting(ctx context.Context, key string, revision int64, value any) (bool, error) {
	saved, err := st.MemStore.CompareSetting(ctx, key, revision, value)
	if saved && st.afterSave != nil {
		fn := st.afterSave
		st.afterSave = nil
		fn()
	}
	return saved, err
}

func (st *receiptRaceStore) PutSettings(ctx context.Context, values map[string]any) error {
	err := st.MemStore.PutSettings(ctx, values)
	if st.afterSave != nil {
		fn := st.afterSave
		st.afterSave = nil
		fn()
	}
	return err
}

func TestModelGroupReceiptMarksLaterWrite(t *testing.T) {
	f := newFakeHub().withMachine()
	f.ownModels = true
	st := &receiptRaceStore{MemStore: &platformtest.MemStore{}}
	s := newServiceOn(t, f, st)
	key := sealedKeyT5(t, s, "receipt-test-key")
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "gw", Kind: "api", API: "messages", BaseURL: "https://provider.invalid", Model: "before",
	}, KeySealed: key})
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.gw", Model: "before"})
	patch := ModelPatch{Model: json.RawMessage(strconv.Quote("approved"))}
	approved, err := s.PrepareModelGroupPatch(context.Background(), "kb", patch, false, false)
	if err != nil {
		t.Fatal(err)
	}
	st.afterSave = func() {
		current, err := s.ModelRecord(context.Background(), "kb")
		if err != nil {
			t.Error(err)
			return
		}
		current.Revision++
		current.Binding.Model = "later"
		if err := st.MemStore.PutSetting(context.Background(), ModelRecordKey("kb"), current); err != nil {
			t.Error(err)
		}
	}
	text, err := s.ApplyModelGroupPatch(context.Background(), approved)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "later write") || !strings.Contains(text, "revision") || !strings.Contains(text, "later") {
		t.Fatalf("receipt hid a subsequent write: %q", text)
	}
}

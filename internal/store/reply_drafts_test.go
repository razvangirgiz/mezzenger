package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestReplyPreviewShowsExactLiveDestination(t *testing.T) {
	recipient := ReplyRecipient{ChatID: "fb:live:42", Name: "Ana", Kind: "individual", LiveJID: "42@msgr", ThreadKey: 42, LinkConfirmed: true}
	preview := recipient.Preview(ReplyDraft{ID: 7, Revision: 2, Text: "Bună"})
	if !strings.Contains(preview, `Live destination: Facebook id 42, live address "42@msgr"`) {
		t.Fatalf("approval preview hides the exact live destination:\n%s", preview)
	}
}

func TestDraftCanOnlyBeClaimedOnceAcrossStores(t *testing.T) {
	path := t.TempDir() + "/drafts.db"
	a, b := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	must(t, a.UpsertChat(ctx, Chat{ID: "x", Name: "Ana", Kind: "individual", FBThreadKey: 42}))
	chat, err := a.Chat(ctx, "x")
	must(t, err)
	recipient := chat.ReplyRecipient()
	draft, err := a.SaveReplyDraft(ctx, 0, 0, "x", "Bună!")
	must(t, err)
	draft, err = a.ApproveReplyDraft(ctx, draft, recipient)
	must(t, err)
	staleRecipient := recipient
	staleRecipient.ThreadKey++
	if _, err := b.ClaimReplyDraft(ctx, draft, staleRecipient); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("approval was accepted for a different recipient: %v", err)
	}
	start, result := make(chan struct{}), make(chan error, 2)
	for _, st := range []*Store{a, b} {
		go func() {
			<-start
			_, err := st.ClaimReplyDraft(ctx, draft, recipient)
			result <- err
		}()
	}
	close(start)
	first, second := <-result, <-result
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrDraftChanged) {
		t.Fatalf("expected exactly one claim: %v and %v", first, second)
	}
	stored, err := b.ReplyDraft(ctx, draft.ID)
	must(t, err)
	if stored.State != DraftSending {
		t.Fatalf("claim is not durable: %+v", stored)
	}
}

func TestPolicyClaimIsAtomicAcrossProcesses(t *testing.T) {
	path := t.TempDir() + "/drafts.db"
	a, b := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	must(t, a.UpsertChat(ctx, Chat{ID: "x", Name: "Ana", Kind: "individual", FBThreadKey: 42}))
	chat, err := a.Chat(ctx, "x")
	must(t, err)
	to := chat.ReplyRecipient()
	d, err := a.SaveReplyDraft(ctx, 0, 0, "x", "First")
	must(t, err)
	d2, err := b.SaveReplyDraft(ctx, d.ID, d.Revision, "x", "Edited")
	must(t, err)
	if _, err := a.ClaimReplyDraftByPolicy(ctx, d, to, 0, 10); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("claimed stale revision: %v", err)
	}
	start, result := make(chan struct{}), make(chan error, 2)
	for _, s := range []*Store{a, b} {
		go func() {
			<-start
			_, err := s.ClaimReplyDraftByPolicy(ctx, d2, to, 0, 10)
			result <- err
		}()
	}
	close(start)
	first, second := <-result, <-result
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrDraftChanged) {
		t.Fatalf("expected exactly one policy claim: %v and %v", first, second)
	}
	stored, err := b.ReplyDraft(ctx, d.ID)
	must(t, err)
	if stored.State != DraftSending || stored.approvedFor != "" {
		t.Fatal("unattended claim must not store human consent")
	}
	stored, err = b.FinishDraft(ctx, stored, DraftApproved, nil)
	must(t, err)
	if _, err := a.ClaimReplyDraftWithinLimit(ctx, stored, to, 0, 10); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("strict server reused policy claim: %v", err)
	}
}

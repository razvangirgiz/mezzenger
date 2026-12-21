package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Fact proposals are what the local rules found in messages: a question a
// person asked, something I promised, a next step. They wait here until
// accepted, which records a fact, or rejected. Nothing is sent to Facebook.

func (s *server) addProposalTools(srv *mcp.Server) {
	local := &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  true,
		OpenWorldHint:   boolPtr(false),
	}
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "propose_contact_facts",
		Title: "Propose contact facts",
		Description: "Run the local rules over a person's recent messages and store fact proposals: asked_about for their questions about a dog, adoption, transport, price or a time; promised for what you said you would do; next_step for what was asked to happen next. " +
			"New live messages are scanned automatically; use this for older messages. A proposal is not a fact. Review with list_fact_proposals. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.proposeContactFacts)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_fact_proposals",
		Title:       "List fact proposals",
		Description: "Pending fact proposals, newest source message first, with the reason, confidence and source message. contact_id and kind are optional filters.",
		Annotations: read,
	}, s.listFactProposals)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "accept_fact_proposal",
		Title: "Accept fact proposals",
		Description: "Record one or more pending proposals as contact facts, the same way upsert_contact_fact does, linked to the source message. " +
			"Accepting again returns the same fact. Pass id or ids. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.acceptFactProposal)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "reject_fact_proposal",
		Title:       "Reject fact proposals",
		Description: "Mark one or more proposals rejected so the same message does not propose them again. A fact already accepted stays. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.rejectFactProposal)
}

type factProposalView struct {
	ID              int64   `json:"id"`
	ContactID       string  `json:"contact_id"`
	Kind            string  `json:"kind"`
	Text            string  `json:"text"`
	Reason          string  `json:"reason,omitempty"`
	Confidence      float64 `json:"confidence"`
	Status          string  `json:"status"`
	SourceChatID    string  `json:"source_chat_id,omitempty"`
	SourceMessageID string  `json:"source_message_id,omitempty"`
	SourceTime      string  `json:"source_time,omitempty"`
	SourceMS        int64   `json:"source_ts_ms,omitempty"`
	FactID          int64   `json:"fact_id,omitempty"`
}

func (s *server) proposalViews(in []store.FactProposal) []factProposalView {
	out := make([]factProposalView, 0, len(in))
	for _, p := range in {
		out = append(out, factProposalView{
			ID: p.ID, ContactID: p.ContactID, Kind: string(p.Kind), Text: p.Text, Reason: p.Reason,
			Confidence: p.Confidence, Status: string(p.Status), SourceChatID: p.SourceChatID,
			SourceMessageID: p.SourceMessageID, SourceTime: s.when(p.SourceTS), SourceMS: p.SourceTS,
			FactID: p.FactID,
		})
	}
	return out
}

type factProposalListOutput struct {
	Proposals []factProposalView `json:"proposals"`
}

func renderProposals(header string, list []factProposalView) string {
	var b strings.Builder
	b.WriteString(header)
	if len(list) == 0 {
		b.WriteString("\n(none)")
	}
	for _, p := range list {
		fmt.Fprintf(&b, "\n- id=%d  %s  %s  %s", p.ID, p.ContactID, p.Kind, p.Text)
		if p.Reason != "" {
			fmt.Fprintf(&b, "  (%s, %.2f)", p.Reason, p.Confidence)
		}
		if p.SourceChatID != "" {
			fmt.Fprintf(&b, "  source=%s/%s", p.SourceChatID, p.SourceMessageID)
		}
		if p.Status != string(store.ProposalPending) {
			fmt.Fprintf(&b, "  %s", p.Status)
		}
		if p.FactID > 0 {
			fmt.Fprintf(&b, "  fact=%d", p.FactID)
		}
	}
	return b.String()
}

type proposeContactFactsInput struct {
	ContactID string `json:"contact_id" jsonschema:"Person to scan, from find_contacts or get_contact."`
	Limit     int    `json:"limit,omitempty" jsonschema:"How many recent messages to scan, 1-500. Default 100."`
}

func (s *server) proposeContactFacts(ctx context.Context, _ *mcp.CallToolRequest, in proposeContactFactsInput) (*mcp.CallToolResult, factProposalListOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, factProposalListOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	found, err := s.store.ProposeFactsForContact(ctx, contactID, in.Limit)
	if errors.Is(err, store.ErrNotFound) {
		return nil, factProposalListOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", contactID)
	}
	if err != nil {
		return nil, factProposalListOutput{}, err
	}
	out := factProposalListOutput{Proposals: s.proposalViews(found)}
	return textResult(renderProposals(count(len(found), "new fact proposal", "new fact proposals")+".", out.Proposals)), out, nil
}

type listFactProposalsInput struct {
	ContactID string `json:"contact_id,omitempty" jsonschema:"Only this person."`
	Kind      string `json:"kind,omitempty" jsonschema:"Only this kind: asked_about, promised, next_step or detail."`
	Limit     int    `json:"limit,omitempty" jsonschema:"How many to return, 1-100. Default 50."`
}

func (s *server) listFactProposals(ctx context.Context, _ *mcp.CallToolRequest, in listFactProposalsInput) (*mcp.CallToolResult, factProposalListOutput, error) {
	found, err := s.store.ListFactProposals(ctx, in.ContactID, in.Kind, clampInt(in.Limit, 50, 100))
	if errors.Is(err, store.ErrNotFound) {
		return nil, factProposalListOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", in.ContactID)
	}
	if err != nil {
		return nil, factProposalListOutput{}, err
	}
	out := factProposalListOutput{Proposals: s.proposalViews(found)}
	return textResult(renderProposals(count(len(found), "pending fact proposal", "pending fact proposals")+".", out.Proposals)), out, nil
}

type proposalDecisionInput struct {
	ID  int64   `json:"id,omitempty" jsonschema:"One proposal id from list_fact_proposals or get_contact."`
	IDs []int64 `json:"ids,omitempty" jsonschema:"Several proposal ids. Use this or id."`
}

func (in proposalDecisionInput) ids() ([]int64, error) {
	ids := make([]int64, 0, len(in.IDs)+1)
	if in.ID != 0 {
		ids = append(ids, in.ID)
	}
	ids = append(ids, in.IDs...)
	if len(ids) == 0 {
		return nil, errors.New("pass id or ids from list_fact_proposals")
	}
	return ids, nil
}

func (s *server) acceptFactProposal(ctx context.Context, _ *mcp.CallToolRequest, in proposalDecisionInput) (*mcp.CallToolResult, factProposalListOutput, error) {
	return s.decideProposals(ctx, in, true)
}

func (s *server) rejectFactProposal(ctx context.Context, _ *mcp.CallToolRequest, in proposalDecisionInput) (*mcp.CallToolResult, factProposalListOutput, error) {
	return s.decideProposals(ctx, in, false)
}

func (s *server) decideProposals(ctx context.Context, in proposalDecisionInput, accept bool) (*mcp.CallToolResult, factProposalListOutput, error) {
	ids, err := in.ids()
	if err != nil {
		return nil, factProposalListOutput{}, err
	}
	var found []store.FactProposal
	if accept {
		found, err = s.store.AcceptFactProposals(ctx, ids)
	} else {
		found, err = s.store.RejectFactProposals(ctx, ids)
	}
	if err != nil {
		var missing *store.MissingProposalError
		if errors.As(err, &missing) {
			return nil, factProposalListOutput{}, fmt.Errorf("fact proposal %d not found; use list_fact_proposals", missing.ID)
		}
		return nil, factProposalListOutput{}, err
	}
	out := factProposalListOutput{Proposals: s.proposalViews(found)}
	verb := "Rejected"
	if accept {
		verb = "Accepted"
	}
	return textResult(renderProposals(fmt.Sprintf("%s %s.", verb, count(len(found), "proposal", "proposals")), out.Proposals)), out, nil
}

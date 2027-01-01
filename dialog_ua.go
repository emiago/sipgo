package sipgo

import (
	"context"
	"fmt"
	"slices"

	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"
)

// DialogUA defines UserAgent that will be used in controling your dialog.
// It needs client handle for cancelation or sending more subsequent request during dialog
type DialogUA struct {
	// Client (required) is used to build and send subsequent request (CANCEL, BYE)
	Client *Client
	// ContactHDR (required) is used as default one to build request/response.
	// You can pass custom on each request, but in dialog it is required to be present
	ContactHDR sip.ContactHeader

	// RewriteContact sends request on source IP instead Contact. Should be used when behind NAT.
	RewriteContact bool
}

func (c *DialogUA) ReadInvite(inviteRequest *sip.Request, tx sip.ServerTransaction) (*DialogServerSession, error) {
	// do some minimal validation
	contact := inviteRequest.Contact()
	if contact == nil {
		return nil, ErrDialogInviteNoContact
	}
	if inviteRequest.CSeq() == nil {
		return nil, fmt.Errorf("no CSEQ header present")
	}

	// Prebuild already to tag for response as it must be same for all responds
	// NewResponseFromRequest will skip this for all 100
	uuid, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("generating dialog to tag failed: %w", err)
	}
	// As we are modifying request we need to perform shallow clone to avoid transaction races
	inviteReq := inviteRequest.Clone()
	to := inviteReq.To()
	if to == nil {
		return nil, fmt.Errorf("no To header present")
	}
	to.Params.Add("tag", uuid.String())
	id, err := sip.DialogIDFromRequestUAS(inviteReq)
	if err != nil {
		return nil, err
	}

	dtx := &DialogServerSession{
		Dialog: Dialog{
			ID:            id, // this id has already prebuilt tag
			InviteRequest: inviteReq,
		},
		inviteTx: tx,
		ua:       c,
	}
	dtx.Init()
	dtx.SetRemoteTarget(&contact.Address)

	if !tx.OnCancel(func(r *sip.Request) {
		state := dtx.LoadState()
		if state < sip.DialogStateEstablished {
			// It is mostly canceled if transaction died before answer
			// NOTE this only happens if we sent provisional and before final response
			dtx.endWithCause(sip.ErrTransactionCanceled)
		}
	}) {
		if err := tx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("transaction terminated already")
	}

	if !tx.OnTerminate(func(key string, err error) {
		// NOTE: do not call any here tx FSM related functions as they can cause deadlock
		state := dtx.LoadState()
		if state < sip.DialogStateEstablished {
			// It is mostly canceled if transaction died before answer
			// NOTE this only happens if we sent provisional and before final response
			// if err == sip.ErrTransactionCanceled {
			// 	dtx.endWithCause(sip.ErrTransactionCanceled)
			// 	return
			// }
			dtx.endWithCause(nil)
		}
	}) {
		if err := tx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("transaction terminated already")
	}

	return dtx, nil
}

func (ua *DialogUA) Invite(ctx context.Context, recipient sip.Uri, body []byte, headers ...sip.Header) (*DialogClientSession, error) {
	req := sip.NewRequest(sip.INVITE, recipient)
	if body != nil {
		req.SetBody(body)
	}

	if recipient.UriParams != nil {
		if tran, _ := recipient.UriParams.Get("transport"); tran != "" {
			req.SetTransport(tran)
		}
	}

	for _, h := range headers {
		req.AppendHeader(h)
	}
	return ua.WriteInvite(ctx, req)
}

func (c *DialogUA) WriteInvite(ctx context.Context, inviteReq *sip.Request, options ...ClientRequestOption) (*DialogClientSession, error) {
	if inviteReq.Contact() == nil {
		// Set contact only if not exists
		inviteReq.AppendHeader(&c.ContactHDR)
	}

	dtx := &DialogClientSession{
		Dialog: Dialog{
			InviteRequest: inviteReq,
		},
		UA: c,
	}
	// Init our dialog
	dtx.Dialog.Init()

	return dtx, dtx.Invite(ctx, options...)
}

// DialogRestoreOptions holds state beyond the original INVITE and response.
//
// Experimental: this API may change in a future release.
type DialogRestoreOptions struct {
	// Zero defaults to the INVITE CSeq in the inviting direction.
	LocalCSeq, RemoteCSeq uint32

	// RemoteTarget restores a refreshed peer Contact URI.
	RemoteTarget *sip.Uri
}

// RestoreClientSession restores an ACKed outbound dialog from its INVITE and 2xx.
// On success the session owns invite. Register the session for routing.
//
// Experimental: this API may change in a future release.
func (ua *DialogUA) RestoreClientSession(invite *sip.Request, answer *sip.Response, opts DialogRestoreOptions) (*DialogClientSession, error) {
	session := &DialogClientSession{UA: ua}
	if err := ua.restoreDialog(&session.Dialog, invite, answer, opts, false); err != nil {
		return nil, err
	}
	return session, nil
}

// RestoreServerSession restores an ACKed inbound dialog from its INVITE and 2xx.
// On success the session owns invite and sets its To tag. Register it for routing.
//
// Experimental: this API may change in a future release.
func (ua *DialogUA) RestoreServerSession(invite *sip.Request, answer *sip.Response, opts DialogRestoreOptions) (*DialogServerSession, error) {
	session := &DialogServerSession{ua: ua}
	if err := ua.restoreDialog(&session.Dialog, invite, answer, opts, true); err != nil {
		return nil, err
	}
	return session, nil
}

func (ua *DialogUA) restoreDialog(dialog *Dialog, invite *sip.Request, answer *sip.Response, opts DialogRestoreOptions, server bool) error {
	// validate we have right requests
	if invite == nil || !invite.IsInvite() || answer == nil || !answer.IsSuccess() {
		return fmt.Errorf("restore dialog: expected initial INVITE and 2xx response")
	}
	inviteCSeq, answerCSeq := invite.CSeq(), answer.CSeq()
	if inviteCSeq == nil || answerCSeq == nil || inviteCSeq.MethodName != sip.INVITE || *inviteCSeq != *answerCSeq {
		return ErrDialogInvalidCseq
	}
	inviteContact, answerContact := invite.Contact(), answer.Contact()
	if inviteContact == nil || answerContact == nil {
		return ErrDialogInviteNoContact
	}

	id, err := sip.DialogIDFromResponse(answer)
	if err != nil {
		return fmt.Errorf("restore dialog: %w", err)
	}

	if invite.From() == nil || invite.To() == nil || invite.CallID() == nil {
		return ErrDialogOutsideDialog
	}

	answerTag, _ := answer.To().Params.Get("tag")
	fromTag, _ := invite.From().Params.Get("tag")
	answerFromTag, _ := answer.From().Params.Get("tag")
	if fromTag == "" || answerTag == "" || fromTag != answerFromTag || invite.CallID().Value() != answer.CallID().Value() {
		return ErrDialogOutsideDialog
	}
	if tag, ok := invite.To().Params.Get("tag"); ok && tag != answerTag {
		return ErrDialogOutsideDialog
	}
	localCSeq, remoteCSeq := opts.LocalCSeq, opts.RemoteCSeq
	invitingCSeq := &localCSeq
	if server {
		invitingCSeq = &remoteCSeq
	}
	if *invitingCSeq == 0 {
		*invitingCSeq = inviteCSeq.SeqNo
	}
	if *invitingCSeq < inviteCSeq.SeqNo {
		return ErrDialogInvalidCseq
	}
	target := &answerContact.Address
	if server {
		invite.To().Params.Add("tag", answerTag)
		target = &inviteContact.Address
	}
	if opts.RemoteTarget != nil {
		target = opts.RemoteTarget
	}
	answer = answer.Clone()
	answer.SetBody(slices.Clone(answer.Body()))
	dialog.ID = id
	dialog.InviteRequest = invite
	dialog.InviteResponse = answer
	dialog.InitWithState(sip.DialogStateConfirmed)
	dialog.SetRemoteTarget(target)
	dialog.lastCSeqNo.Store(localCSeq)
	dialog.remoteCSeqNo.Store(remoteCSeq)
	return nil
}

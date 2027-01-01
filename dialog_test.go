package sipgo

import (
	"context"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/emiago/sipgo/siptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialogState(t *testing.T) {
	inv, _, _ := createTestInvite(t, "sip:nowhere", "udp", "127.0.0.1")
	d := Dialog{
		InviteRequest: inv,
	}
	d.Init()

	ch := d.StateRead()
	ch2 := d.StateRead()
	go func() {
		d.setState(sip.DialogStateEstablished)
		d.setState(sip.DialogStateConfirmed)
		d.setState(sip.DialogStateEnded)
	}()

	assert.Equal(t, sip.DialogStateEstablished, <-ch)
	assert.Equal(t, sip.DialogStateConfirmed, <-ch)
	assert.Equal(t, sip.DialogStateEnded, <-ch)

	assert.Equal(t, sip.DialogStateEstablished, <-ch2)
	assert.Equal(t, sip.DialogStateConfirmed, <-ch2)
	assert.Equal(t, sip.DialogStateEnded, <-ch2)

}

func BenchmarkDialogSettingState(b *testing.B) {
	inv, _, _ := createTestInvite(b, "sip:nowhere", "udp", "127.0.0.1")
	d := Dialog{
		InviteRequest: inv,
	}
	d.Init()
	mustBeCalled := false
	d.OnState(func(s sip.DialogState) {
		mustBeCalled = true
	})
	for i := 0; i < b.N; i++ {
		d.setState(sip.DialogStateConfirmed)
	}

	if !mustBeCalled {
		b.Error("On state not called")
	}

}

func TestDialogRestoreValidatesInviteAnswer(t *testing.T) {
	invite, _, _ := createTestInvite(t, "sip:callee@example.com", "udp", "example.com:5060")
	invite.AppendHeader(sip.NewHeader("Contact", "<sip:caller@caller.example.com:5060>"))
	answer := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)
	answer.AppendHeader(sip.NewHeader("Contact", "<sip:callee@callee.example.com>"))

	client := testClient(t, func(req *sip.Request) *sip.Response {
		return sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
	})
	ua := DialogUA{Client: client}

	active, err := ua.WriteInvite(context.Background(), invite.Clone())
	require.NoError(t, err)
	defer active.inviteTx.Terminate()
	require.Zero(t, active.RemoteCSEQ())

	// Check wiht bad sequence
	_, err = ua.RestoreServerSession(invite, answer, DialogRestoreOptions{RemoteCSeq: invite.CSeq().SeqNo - 1})
	require.ErrorIs(t, err, ErrDialogInvalidCseq)
	require.False(t, invite.To().Params.Has("tag"))

	// wrong call fails with outside dialog
	wrongCall := answer.Clone()
	otherID := sip.CallIDHeader("other-call")
	wrongCall.ReplaceHeader(&otherID)
	_, err = ua.RestoreClientSession(invite, wrongCall, DialogRestoreOptions{})
	require.ErrorIs(t, err, ErrDialogOutsideDialog)
	provisional := sip.NewResponseFromRequest(invite, 180, "Ringing", nil)
	_, err = ua.RestoreServerSession(invite, provisional, DialogRestoreOptions{})
	require.Error(t, err)

	restored, err := ua.RestoreClientSession(invite, answer, DialogRestoreOptions{})
	require.NoError(t, err)
	require.Equal(t, invite.CSeq().SeqNo, restored.CSEQ())
	require.Zero(t, restored.RemoteCSEQ())
}

func TestDialogRestoreBye(t *testing.T) {
	t.Run("client reads BYE", func(t *testing.T) {
		invite, callID, callerTag := createTestInvite(t, "sip:callee@example.com", "udp", "example.com:5060")
		invite.AppendHeader(sip.NewHeader("Contact", "<sip:caller@caller.example.com>"))
		answer := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)
		answer.AppendHeader(sip.NewHeader("Contact", "<sip:callee@callee.example.com>"))
		calleeTag, _ := answer.To().Params.Get("tag")
		ua := DialogUA{Client: testClient(t, nil)}
		dialog, err := ua.RestoreClientSession(invite, answer, DialogRestoreOptions{})
		require.NoError(t, err)

		bye := createTestBye(t, "sip:caller@caller.example.com", "udp", "callee.example.com:5060", callID, calleeTag, callerTag)
		bye.CSeq().MethodName = sip.BYE
		tx := siptest.NewServerTxRecorder(bye)
		defer tx.Terminate()
		require.NoError(t, dialog.ReadBye(bye, tx))
		responses := tx.Result()
		require.Len(t, responses, 1)
		require.Equal(t, sip.StatusOK, responses[0].StatusCode)
		require.Equal(t, sip.DialogStateEnded, dialog.LoadState())
	})

	t.Run("server reads BYE", func(t *testing.T) {
		invite, callID, callerTag := createTestInvite(t, "sip:callee@example.com", "udp", "example.com:5060")
		invite.AppendHeader(sip.NewHeader("Contact", "<sip:caller@caller.example.com>"))
		answer := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)
		answer.AppendHeader(sip.NewHeader("Contact", "<sip:callee@callee.example.com>"))
		calleeTag, _ := answer.To().Params.Get("tag")
		byeCSeq := invite.CSeq().SeqNo + 1
		ua := DialogUA{Client: testClient(t, nil)}
		dialog, err := ua.RestoreServerSession(invite, answer, DialogRestoreOptions{})
		require.NoError(t, err)

		bye := createTestBye(t, "sip:callee@callee.example.com", "udp", "caller.example.com:5060", callID, callerTag, calleeTag)
		bye.CSeq().MethodName = sip.BYE
		bye.CSeq().SeqNo = byeCSeq
		tx := siptest.NewServerTxRecorder(bye)
		defer tx.Terminate()
		require.NoError(t, dialog.ReadBye(bye, tx))
		responses := tx.Result()
		require.Len(t, responses, 1)
		require.Equal(t, sip.StatusOK, responses[0].StatusCode)
		require.Equal(t, sip.DialogStateEnded, dialog.LoadState())
	})

	t.Run("client writes BYE", func(t *testing.T) {
		invite, _, _ := createTestInvite(t, "sip:callee@example.com", "udp", "example.com:5060")
		invite.AppendHeader(sip.NewHeader("Contact", "<sip:caller@caller.example.com>"))
		answer := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)
		answer.AppendHeader(sip.NewHeader("Contact", "<sip:callee@callee.example.com>"))

		var sentMethod sip.RequestMethod
		var sentTarget string
		client := testClient(t, func(req *sip.Request) *sip.Response {
			sentMethod = req.Method
			sentTarget = req.Recipient.String()
			return sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
		})
		ua := DialogUA{Client: client, ContactHDR: *invite.Contact()}
		dialog, err := ua.RestoreClientSession(invite, answer, DialogRestoreOptions{})
		require.NoError(t, err)
		dialog.SetRemoteTarget(&sip.Uri{User: "callee", Host: "refreshed.example.com"})

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, dialog.Bye(ctx))
		require.Equal(t, sip.BYE, sentMethod)
		require.Equal(t, "sip:callee@refreshed.example.com", sentTarget)
		require.Equal(t, sip.DialogStateEnded, dialog.LoadState())
	})

	t.Run("server writes BYE", func(t *testing.T) {
		invite, _, _ := createTestInvite(t, "sip:callee@example.com", "udp", "example.com:5060")
		invite.AppendHeader(sip.NewHeader("Contact", "<sip:caller@caller.example.com>"))
		answer := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)
		answer.AppendHeader(sip.NewHeader("Contact", "<sip:callee@callee.example.com>"))

		var sentMethod sip.RequestMethod
		var sentTarget string
		client := testClient(t, func(req *sip.Request) *sip.Response {
			sentMethod = req.Method
			sentTarget = req.Recipient.String()
			return sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
		})
		ua := DialogUA{Client: client, ContactHDR: *answer.Contact()}
		target := sip.Uri{User: "caller", Host: "refreshed.example.com"}
		dialog, err := ua.RestoreServerSession(invite, answer, DialogRestoreOptions{RemoteTarget: &target})
		require.NoError(t, err)
		restoredTarget, ok := dialog.Dialog.RemoteTarget()
		require.True(t, ok)
		require.Equal(t, target, restoredTarget)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, dialog.Bye(ctx))
		require.Equal(t, sip.BYE, sentMethod)
		require.Equal(t, target.String(), sentTarget)
		require.Equal(t, sip.DialogStateEnded, dialog.LoadState())
	})
}

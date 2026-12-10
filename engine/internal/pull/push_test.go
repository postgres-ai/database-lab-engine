/*
2026 © Postgres.ai
*/

package pull

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestSyncer_Push_PlanResponseTimeout(t *testing.T) {
	saved := responseTimeout
	responseTimeout = 100 * time.Millisecond

	t.Cleanup(func() { responseTimeout = saved })

	stop := make(chan struct{})

	// the server notices that the client went away only once the body is read.
	remoteSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	t.Cleanup(remoteSrv.Close)
	t.Cleanup(func() { close(stop) })

	store := NewRemoteStore(filepath.Join(t.TempDir(), "remotes.json"))
	store.AllowLoopback = true
	_, err := store.AddRemote(models.RemoteConfig{Name: "cloud", URL: remoteSrv.URL})
	require.NoError(t, err)

	manifest := models.SnapshotManifest{GUID: "9002", SnapshotName: "local_pool/dataset_1@snap_02", Branch: "main"}
	syncer := NewSyncer(store, &fakeStreamRunner{}, LocalEnv{}, "local_pool/dataset_1")

	done := make(chan error, 1)

	go func() {
		_, err := syncer.Push(context.Background(), models.PushRequest{Remote: "cloud", Branch: "main"}, manifest)
		done <- err
	}()

	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the push did not give up on the plan")
	}

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "failed to contact remote push-plan endpoint")
}

func TestParseRemotePushResponse_Failures(t *testing.T) {
	const (
		dataset  = "cloud_pool/dataset_1"
		snapshot = dataset + "@snap_01"
		endedMsg = "resumed receive ended before the branch head: received " + snapshot + " into " + dataset + "; push again to send the rest"
		busyMsg  = "receive in progress on " + dataset + ": held by " + LockHolderPull
	)

	ended := &models.PushReceiveResult{Branch: "main", Dataset: dataset, Snapshot: snapshot, BytesReceived: 64, Resumed: true, Compatible: true}
	interrupted := &models.PushReceiveResult{Branch: "main", Dataset: dataset, BytesReceived: 64, ResumeToken: "1-abc", Compatible: true}

	testCases := []struct {
		name    string
		status  int
		body    string
		result  *models.PushReceiveResult
		wantErr error
		message string
	}{
		{name: "resumed stream that ended before the head", status: http.StatusBadGateway, result: ended, wantErr: ErrResumeEndedBeforeHead,
			body:    `{"code":"RESUME_ENDED_BEFORE_HEAD","message":"` + endedMsg + `","branch":"main","dataset":"` + dataset + `","snapshot":"` + snapshot + `","bytes_received":64}`,
			message: endedMsg},
		{name: "ended before the head with a message of another wording", status: http.StatusBadGateway, wantErr: ErrResumeEndedBeforeHead,
			body:   `{"code":"RESUME_ENDED_BEFORE_HEAD","message":"stopped early","snapshot":"` + snapshot + `"}`,
			result: &models.PushReceiveResult{Snapshot: snapshot, Resumed: true, Compatible: true}, message: ErrResumeEndedBeforeHead.Error() + ": stopped early"},
		{name: "target busy with another receive", status: http.StatusLocked, body: `{"code":"RECEIVE_IN_PROGRESS","message":"` + busyMsg + `"}`,
			wantErr: ErrReceiveInProgress, message: busyMsg},
		{name: "branch owned locally", status: http.StatusConflict,
			body:    `{"code":"BRANCH_OWNED_LOCALLY","message":"` + ErrBranchOwnedLocally.Error() + `","resume_token":"1-abc"}`,
			wantErr: ErrBranchOwnedLocally, message: ErrBranchOwnedLocally.Error()},
		{name: "unrelated partial receive", status: http.StatusConflict,
			body:    `{"code":"PARTIAL_RECEIVE_EXISTS","message":"` + ErrPartialReceiveExists.Error() + `"}`,
			wantErr: ErrPartialReceiveExists, message: ErrPartialReceiveExists.Error()},
		{name: "interrupted receive with a resume token", status: http.StatusBadGateway, result: interrupted, message: "stream interrupted",
			body: `{"code":"BAD_REQUEST","message":"stream interrupted","branch":"main","dataset":"` + dataset + `","bytes_received":64,"resume_token":"1-abc"}`},
		{name: "plain failure", status: http.StatusBadRequest, body: `{"code":"BAD_REQUEST","message":"zfs receive failed"}`, message: "zfs receive failed"},
		{name: "governance reason", status: http.StatusBadRequest, body: `{"reason":"not allowed"}`, message: "not allowed"},
		{name: "body that is not json", status: http.StatusBadGateway, body: `<html>`, message: "remote receive failed with HTTP 502 (Bad Gateway)"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := parseRemotePushResponse(tc.status, []byte(tc.body), "receive")
			require.EqualError(t, err, tc.message)
			assert.Equal(t, tc.result, result)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}

			for _, sentinel := range []error{ErrResumeEndedBeforeHead, ErrReceiveInProgress} {
				if sentinel != tc.wantErr {
					assert.NotErrorIs(t, err, sentinel)
				}
			}
		})
	}
}

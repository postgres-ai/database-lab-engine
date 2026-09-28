package msgproc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/joe/features/definition"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/connection"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/models"
	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/services/usermanager"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/client/dblabapi"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	dblabmodels "gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestIdleSessionLogPrivacy(t *testing.T) {
	for _, mode := range []string{"channel", "direct"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestIdleSessionLogProcess$")
			cmd.Env = append(os.Environ(), "IDLE_TEST_MODE="+mode)
			output, err := cmd.CombinedOutput()
			require.False(t, strings.Contains(string(output), "fixture-idle-password"), "password appeared in debug logs")
			require.NoError(t, err, "idle session checks failed")
			for _, id := range []string{"fixture-user", "fixture-channel", "fixture-session", "fixture-clone"} {
				require.Contains(t, string(output), id)
			}
		})
	}
}

type idleSessionMessenger struct {
	connection.Messenger
	messages int
}

func (m *idleSessionMessenger) Publish(_ *models.Message) error {
	m.messages++
	return nil
}

func TestIdleSessionLogProcess(t *testing.T) {
	mode := os.Getenv("IDLE_TEST_MODE")
	if mode == "" {
		return
	}

	log.SetDebug(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, err := dblabapi.NewClient(dblabapi.Options{Host: server.URL})
	require.NoError(t, err)
	user := &usermanager.User{
		UserInfo: models.UserInfo{ID: "fixture-user"},
		Session: usermanager.UserSession{
			ChannelID: "fixture-channel", PlatformSessionID: "fixture-session", Direct: mode == "direct",
			LastActionTs: time.Now().Add(-time.Hour),
			Clone:        &dblabmodels.Clone{ID: "fixture-clone", Metadata: dblabmodels.CloneMetadata{MaxIdleMinutes: 1}},
			ConnParams:   models.Clone{Password: "fixture-idle-password"},
		},
	}
	messenger := &idleSessionMessenger{}
	service := &ProcessingService{
		DBLab: client, messenger: messenger,
		UserManager: usermanager.NewUserManager(nil, definition.Quota{}, usermanager.UserList{"fixture-user": user}),
	}
	service.CheckIdleSessions(context.Background())
	require.Nil(t, user.Session.Clone)
	require.Empty(t, user.Session.ConnParams.Password)
	require.Equal(t, 1, messenger.messages)
}

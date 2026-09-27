package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/config"
)

func TestCheckPlatformTokenLogPrivacy(t *testing.T) {
	for _, mode := range []string{"code", "message", "success"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCheckPlatformTokenProcess$")
			cmd.Env = append(os.Environ(), "TOKEN_TEST_MODE="+mode)
			output, err := cmd.CombinedOutput()
			require.False(t, strings.Contains(string(output), "fixture-access-token"), "token appeared in process logs")
			require.NoError(t, err, "token process checks failed")
		})
	}
}

func TestCheckPlatformTokenProcess(t *testing.T) {
	mode := os.Getenv("TOKEN_TEST_MODE")
	if mode == "" {
		return
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/rpc/dblab_token_check", r.URL.Path)
		var request TokenCheckRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		assert.Equal(t, "fixture-access-token", request.Token)
		switch mode {
		case "code":
			fmt.Fprint(w, `{"code":"denied"}`)
		case "message":
			fmt.Fprint(w, `{"message":"denied"}`)
		default:
			fmt.Fprint(w, `{"org_id":42}`)
		}
	}))
	defer server.Close()

	client, err := NewClient(config.Platform{URL: server.URL})
	require.NoError(t, err)
	response, err := client.CheckPlatformToken(context.Background(), TokenCheckRequest{Token: "fixture-access-token"})
	if mode == "success" {
		require.NoError(t, err)
		require.Equal(t, uint(42), response.OrganizationID)
		return
	}

	require.ErrorContains(t, err, "denied")
}

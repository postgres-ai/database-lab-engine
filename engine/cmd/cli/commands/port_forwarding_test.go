package commands

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"flag"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestBuildTunnel_VerifiesServerKey(t *testing.T) {
	const server = "bastion.example:2222"

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".ssh")
	require.NoError(t, os.Mkdir(dir, 0700))

	_, identity, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(identity, "")
	require.NoError(t, err)
	identityFile := filepath.Join(dir, "id_ed25519")
	require.NoError(t, os.WriteFile(identityFile, pem.EncodeToMemory(block), 0600))

	flags := flag.NewFlagSet("port-forward", flag.ContinueOnError)
	flags.String(FwServerURLKey, "ssh://user@"+server, "")
	flags.String(IdentityFileKey, identityFile, "")
	flags.Bool(InsecureKey, true, "")
	ctx := cli.NewContext(&cli.App{}, flags, nil)
	target := &url.URL{Host: "database.example:5432"}

	_, err = BuildTunnel(ctx, target)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "known_hosts")

	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostKey, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	otherKey, err := ssh.NewPublicKey(identity.Public())
	require.NoError(t, err)
	line := knownhosts.Line([]string{server}, hostKey)
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2222}

	for _, tc := range []struct {
		name, entry, wantErr string
	}{
		{"trusted", line, ""},
		{"hashed", knownhosts.Line([]string{knownhosts.HashHostname(knownhosts.Normalize(server))}, hostKey), ""},
		{"unknown", "", "key is unknown"},
		{"wrong port", knownhosts.Line([]string{"bastion.example:22"}, hostKey), "key is unknown"},
		{"wrong host", knownhosts.Line([]string{target.Host}, hostKey), "key is unknown"},
		{"changed", knownhosts.Line([]string{server}, otherKey), "key mismatch"},
		{"revoked", line + "\n@revoked " + line, "key is revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(tc.entry), 0600))
			tunnel, err := BuildTunnel(ctx, target)
			require.NoError(t, err)
			require.Equal(t, server, tunnel.Endpoints.Server)
			err = tunnel.Config.HostKeyCallback(tunnel.Endpoints.Server, remote, hostKey)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorContains(t, err, server)
		})
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "known_hosts"), []byte("invalid"), 0600))
	_, err = BuildTunnel(ctx, target)
	require.ErrorContains(t, err, "known_hosts")
}

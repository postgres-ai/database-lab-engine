/*
2020 © Postgres.ai
*/

// Package commands provides general resources for CLI.
package commands

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v2"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"gitlab.com/postgres-ai/database-lab/v3/internal/portfwd"
)

// BuildTunnel creates an SSH tunnel that verifies the forwarding server against ~/.ssh/known_hosts.
func BuildTunnel(cliCtx *cli.Context, remoteHost *url.URL) (*portfwd.SSHTunnel, error) {
	localEndpoint := forwardingLocalEndpoint(remoteHost, cliCtx.String(FwLocalPortKey))

	serverURL, err := url.Parse(cliCtx.String(FwServerURLKey))
	if err != nil {
		return nil, err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("cannot locate ~/.ssh/known_hosts: %w", err)
	}

	path := filepath.Join(home, ".ssh", "known_hosts")

	verify, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("cannot load ssh host keys for %s from %s: %w", serverURL.Host, path, err)
	}

	authMethod, err := getAuthMethod(cliCtx)
	if err != nil {
		return nil, err
	}

	sshConfig := &ssh.ClientConfig{
		User: serverURL.User.Username(),
		Auth: []ssh.AuthMethod{authMethod},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := verify(hostname, remote, key); err != nil {
				return fmt.Errorf("cannot verify %s host key for %s in %s: %w", key.Type(), hostname, path, err)
			}

			return nil
		},
	}

	tunnel := portfwd.NewTunnel(localEndpoint, serverURL.Host, remoteHost.Host, sshConfig)

	return tunnel, nil
}

func forwardingLocalEndpoint(remoteURL *url.URL, localPort string) string {
	if localPort == "" {
		localPort = remoteURL.Port()
	}

	return fmt.Sprintf("%s:%s", "127.0.0.1", localPort)
}

func getAuthMethod(cliCtx *cli.Context) (ssh.AuthMethod, error) {
	if cliCtx.String(IdentityFileKey) != "" {
		authMethod, err := portfwd.ReadAuthFromIdentityFile(cliCtx.String(IdentityFileKey))
		if err != nil {
			return nil, err
		}

		return authMethod, nil
	}

	if sshAgent := portfwd.SSHAgent(); sshAgent != nil {
		return sshAgent, nil
	}

	return nil, errors.New("no auth method found. Either define `--identity-file` flag or add your certificate to the SSH agent")
}

// BuildHostname builds a hostname string.
func BuildHostname(host, port string) string {
	return fmt.Sprintf("%s:%s", host, port)
}

// CheckForwardingServerURL checks if the forwarding server URL is set.
func CheckForwardingServerURL(cliCtx *cli.Context) error {
	if cliCtx.String(FwServerURLKey) == "" {
		return NewActionError(`Forwarding server URL is required. 
Use a global configuration flag 'forwarding-server-url' or set up the environment variable 'DBLAB_FORWARDING_SERVER_URL'.`)
	}

	return nil
}

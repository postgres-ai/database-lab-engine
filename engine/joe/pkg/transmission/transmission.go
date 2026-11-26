/*
2019 © Postgres.ai
*/

// Package transmission contains runners to translate user commands to retrieve meta information from storage.
package transmission

import (
	"strings"

	"github.com/pkg/errors"
)

// ValidateCommand permits only supported psql metadata commands with safe arguments.
func ValidateCommand(command string) error {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return errors.New("empty command")
	}

	switch fields[0] {
	case `\d`, `\d+`, `\dt`, `\dt+`, `\di`, `\di+`, `\l`, `\l+`, `\dv`, `\dv+`, `\dm`, `\dm+`:
	default:
		return errors.New("unsupported psql command")
	}

	command = strings.TrimLeft(command, " \t")
	if strings.ContainsAny(command[1:], "`|\\\n\r;") {
		return errors.New("psql command contains forbidden characters")
	}

	return nil
}

type Runner interface {
	Run(command string) (output string, err error)
}

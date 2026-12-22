/*
2020 © Postgres.ai
*/

package lvm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLVMOutput(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantErr   bool
		wantLen   int
		wantFirst string
	}{
		{name: "invalid JSON", input: `not valid json`, wantErr: true},
		{name: "empty report array", input: `{"report":[]}`, wantErr: true},
		{
			name:      "valid single entry",
			input:     `{"report":[{"lv":[{"lv_name":"data","vg_name":"vg0","lv_attr":"","lv_size":"10G","pool_lv":"","origin":"","data_percent":""}]}]}`,
			wantLen:   1,
			wantFirst: "data",
		},
		{
			name:      "multiple report entries uses first only",
			input:     `{"report":[{"lv":[{"lv_name":"first","vg_name":"vg0","lv_attr":"","lv_size":"1G","pool_lv":"","origin":"","data_percent":""}]},{"lv":[{"lv_name":"second","vg_name":"vg0","lv_attr":"","lv_size":"2G","pool_lv":"","origin":"","data_percent":""}]}]}`,
			wantLen:   1,
			wantFirst: "first",
		},
		{name: "empty volumes in report", input: `{"report":[{"lv":[]}]}`, wantLen: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumes, err := parseLVMOutput(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Len(t, volumes, tt.wantLen)

			if tt.wantFirst != "" {
				require.NotEmpty(t, volumes)
				assert.Equal(t, tt.wantFirst, volumes[0].Name)
			}
		})
	}
}

type removalRunner struct {
	output             string
	removeErr, listErr error
}

func (r removalRunner) Run(cmd string, _ ...bool) (string, error) {
	switch cmd {
	case "umount /mnt/c1":
		return "", nil
	case "lvremove --yes vg0/c1":
		return "", r.removeErr
	case "lvs --reportformat json -o vg_name,lv_name vg0":
		return r.output, r.listErr
	default:
		return "", errors.New("unexpected command")
	}
}

func TestRemoveVolume(t *testing.T) {
	failed := errors.New("lvremove failed")
	missing := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"c10"}]}]}`
	for _, tc := range []struct {
		name, output                string
		removeErr, listErr, wantErr error
	}{
		{"removed", "", nil, nil, nil},
		{"already absent", missing, failed, nil, nil},
		{"still present", `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"c1"}]}]}`, failed, nil, failed},
		{"unavailable group", missing, failed, errors.New("no volume group"), failed},
		{"different group", `{"report":[{"lv":[{"vg_name":"vg1","lv_name":"c10"}]}]}`, failed, nil, failed},
		{"incomplete report", `{"report":[{}]}`, failed, nil, failed},
		{"missing name", `{"report":[{"lv":[{"vg_name":"vg0"}]}]}`, failed, nil, failed},
		{"invalid report", "invalid", failed, nil, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := removalRunner{output: tc.output, removeErr: tc.removeErr, listErr: tc.listErr}
			require.ErrorIs(t, RemoveVolume(r, "vg0", "base", "c1", "/mnt"), tc.wantErr)
		})
	}
}

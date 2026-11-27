/*
2026 © Postgres.ai
*/

package branching

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitPropertySet(t *testing.T) {
	tests := []struct {
		value string
		want  []string
	}{
		{value: "", want: nil},
		{value: "-", want: nil},
		{value: ",", want: nil},
		{value: "-,-", want: nil},
		{value: "main", want: []string{"main"}},
		{value: "main,feature", want: []string{"main", "feature"}},
		{value: "main, feature", want: []string{"main", "feature"}},
		{value: "main,,feature,-", want: []string{"main", "feature"}},
		{value: "main,feature,main", want: []string{"main", "feature"}},
		{value: "-dev-,feature-", want: []string{"-dev-", "feature-"}},
	}

	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			assert.Equal(t, tc.want, SplitPropertySet(tc.value))
		})
	}
}

func TestPropertySetChanges(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		item        string
		wantAdded   string
		wantRemoved string
		wantIn      bool
	}{
		{name: "add to unset", value: "-", item: "main", wantAdded: "main", wantRemoved: ""},
		{name: "add to empty", value: "", item: "main", wantAdded: "main", wantRemoved: ""},
		{name: "append new item", value: "main", item: "dev", wantAdded: "main,dev", wantRemoved: "main"},
		{name: "existing item is not repeated", value: "main,dev", item: "dev", wantAdded: "main,dev", wantRemoved: "main", wantIn: true},
		{name: "last item removed leaves nothing", value: "main", item: "main", wantAdded: "main", wantRemoved: "", wantIn: true},
		{name: "blank item changes nothing", value: "main", item: "", wantAdded: "main", wantRemoved: "main"},
		{name: "unset marker is never an item", value: "main", item: "-", wantAdded: "main", wantRemoved: "main"},
		{name: "item is matched whole", value: "main,main2", item: "main", wantAdded: "main,main2", wantRemoved: "main2", wantIn: true},
		{name: "stored value is normalized", value: "main, dev,,-", item: "x", wantAdded: "main,dev,x", wantRemoved: "main,dev"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantAdded, AddToPropertySet(tc.value, tc.item))
			assert.Equal(t, tc.wantRemoved, RemoveFromPropertySet(tc.value, tc.item))
			assert.Equal(t, tc.wantIn, InPropertySet(tc.value, tc.item))
		})
	}
}

/*
2026 © Postgres.ai
*/

package branching

import (
	"slices"
	"strings"
)

const (
	// PropertySetSeparator separates the items of a set kept in one ZFS user property,
	// such as the branches in dle:branch or the snapshots in dle:child.
	PropertySetSeparator = ","

	// PropertySetUnset is what ZFS prints for a property without a value. It is also the value
	// written to clear a set, so it never counts as an item.
	PropertySetUnset = "-"
)

// SplitPropertySet returns the items of a set property in their stored order, without blanks,
// unset markers or duplicates. An unset or empty value has no items.
func SplitPropertySet(value string) []string {
	var items []string

	for _, item := range strings.Split(value, PropertySetSeparator) {
		item = strings.TrimSpace(item)

		if item == "" || item == PropertySetUnset || slices.Contains(items, item) {
			continue
		}

		items = append(items, item)
	}

	return items
}

// InPropertySet reports whether item is one of the items of a set property.
func InPropertySet(value, item string) bool {
	return slices.Contains(SplitPropertySet(value), item)
}

// AddToPropertySet returns the set property with item appended, unless it is already there.
// A blank or unset item adds nothing.
func AddToPropertySet(value, item string) string {
	return JoinPropertySet(SplitPropertySet(value + PropertySetSeparator + item))
}

// RemoveFromPropertySet returns the set property without item. The result is empty when no items remain.
func RemoveFromPropertySet(value, item string) string {
	items := slices.DeleteFunc(SplitPropertySet(value), func(existing string) bool { return existing == item })

	return JoinPropertySet(items)
}

// JoinPropertySet renders items as the value of a set property.
func JoinPropertySet(items []string) string {
	return strings.Join(items, PropertySetSeparator)
}

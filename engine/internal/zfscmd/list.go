/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// Unset is what zfs prints for a property that has no value.
	Unset = "-"

	nameColumn     = "name"
	fieldSeparator = "\t"
	lineSeparator  = "\n"
	listSeparator  = ","
)

// DatasetType selects the kind of datasets a command reports.
type DatasetType string

const (
	// TypeFilesystem selects filesystems.
	TypeFilesystem DatasetType = "filesystem"
	// TypeSnapshot selects snapshots.
	TypeSnapshot DatasetType = "snapshot"
	// TypeBookmark selects bookmarks.
	TypeBookmark DatasetType = "bookmark"
)

// getColumns are the columns Get asks for, in the order parseProperties reads them.
var getColumns = []string{"name", "property", "value", "source"}

// SortKey orders the output of List by a property.
type SortKey struct {
	Property   string
	Descending bool
}

// Scope selects the datasets a read command covers.
type Scope struct {
	// Targets are the datasets to start from. Empty means every imported pool.
	Targets []string
	// Types limits the result to the given dataset types. Empty keeps the zfs default.
	Types []DatasetType
	// Recursive includes all descendants of the targets.
	Recursive bool
	// Depth limits how many levels below the targets are included. Zero means no limit.
	Depth int
}

// ListOptions describes a zfs list query.
type ListOptions struct {
	Scope
	// Columns are the properties to read, one per output column.
	Columns []string
	// Sort orders the result; keys are applied in the given order.
	Sort []SortKey
}

// Record is one line of zfs list output.
type Record struct {
	index  map[string]int
	fields []string
}

// Raw returns the value of column exactly as zfs printed it. A column the listing did not ask for
// is an error: reading it as empty would pass for an unset property.
func (r Record) Raw(column string) (string, error) {
	i, ok := r.index[column]
	if !ok {
		return "", fmt.Errorf("zfs list did not request column %q", column)
	}

	return r.fields[i], nil
}

// Value returns the value of column, or an empty string when the property is unset.
func (r Record) Value(column string) (string, error) {
	raw, err := r.Raw(column)

	return normalize(raw), err
}

// Reader reads several columns of one record and keeps the first failure, so a caller that fills
// a structure checks Err once after the last read.
type Reader struct {
	record Record
	err    error
}

// Reader returns a Reader over the record.
func (r Record) Reader() *Reader {
	return &Reader{record: r}
}

// Raw returns the value of column exactly as zfs printed it, or an empty string after a failure.
func (r *Reader) Raw(column string) string {
	raw, err := r.record.Raw(column)
	if err != nil && r.err == nil {
		r.err = err
	}

	return raw
}

// Value returns the value of column, or an empty string when the property is unset or after a failure.
func (r *Reader) Value(column string) string {
	return normalize(r.Raw(column))
}

// Err returns the first failure of the reads made so far.
func (r *Reader) Err() error {
	return r.err
}

// List runs zfs list and returns one Record per dataset. Numeric values are exact (-p).
func (c *Client) List(ctx context.Context, opts ListOptions) ([]Record, error) {
	if len(opts.Columns) == 0 {
		return nil, fmt.Errorf("zfs list needs at least one column")
	}

	if err := checkPropertyNames(opts.Columns...); err != nil {
		return nil, err
	}

	scope, err := opts.Scope.args()
	if err != nil {
		return nil, err
	}

	args := append([]string{"list", "-H", "-p"}, scope...)

	for _, key := range opts.Sort {
		if err := checkPropertyNames(key.Property); err != nil {
			return nil, err
		}

		args = append(args, sortFlag(key.Descending), key.Property)
	}

	args = append(args, "-o", strings.Join(opts.Columns, listSeparator))
	args = append(args, opts.Targets...)

	out, err := c.query(ctx, args)
	if err != nil {
		return nil, err
	}

	return parseRecords(out, opts.Columns)
}

// GetOptions describes a zfs get query.
type GetOptions struct {
	Scope
	// Properties are the properties to read.
	Properties []string
	// Sources limits the result to values that come from the given sources, such as "local".
	Sources []string
}

// Property is one property of one dataset, as reported by zfs get.
type Property struct {
	Dataset string
	Name    string
	// Raw is the value exactly as zfs printed it.
	Raw string
	// Source says where the value comes from: "local", "default", "inherited from <dataset>" or "-".
	Source string
}

// Value returns the property value, or an empty string when the property is unset.
func (p Property) Value() string {
	return normalize(p.Raw)
}

// Get runs zfs get and returns one Property per dataset and property. Numeric values are exact (-p).
func (c *Client) Get(ctx context.Context, opts GetOptions) ([]Property, error) {
	if len(opts.Properties) == 0 {
		return nil, fmt.Errorf("zfs get needs at least one property")
	}

	if len(opts.Targets) == 0 {
		return nil, fmt.Errorf("zfs get needs at least one target")
	}

	if err := checkPropertyNames(opts.Properties...); err != nil {
		return nil, err
	}

	if err := checkNames("source", opts.Sources...); err != nil {
		return nil, err
	}

	scope, err := opts.Scope.args()
	if err != nil {
		return nil, err
	}

	args := append([]string{"get", "-H", "-p", "-o", strings.Join(getColumns, listSeparator)}, scope...)

	if len(opts.Sources) > 0 {
		args = append(args, "-s", strings.Join(opts.Sources, listSeparator))
	}

	args = append(args, strings.Join(opts.Properties, listSeparator))
	args = append(args, opts.Targets...)

	out, err := c.query(ctx, args)
	if err != nil {
		return nil, err
	}

	return parseProperties(out)
}

// GetValue reads one property of one dataset and returns an empty string when it is unset.
func (c *Client) GetValue(ctx context.Context, target, property string) (string, error) {
	properties, err := c.Get(ctx, GetOptions{Scope: Scope{Targets: []string{target}}, Properties: []string{property}})
	if err != nil {
		return "", err
	}

	if len(properties) != 1 {
		return "", fmt.Errorf("zfs get returned %d values for property %s of %s, expected one", len(properties), property, target)
	}

	return properties[0].Value(), nil
}

// Exists reports whether the filesystem, volume or snapshot with exactly this name exists.
// A bookmark is not found this way: zfs lists bookmarks only when asked for that type.
func (c *Client) Exists(ctx context.Context, name string) (bool, error) {
	_, err := c.List(ctx, ListOptions{Scope: Scope{Targets: []string{name}}, Columns: []string{nameColumn}})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return true, nil
}

// args renders the scope as options. Targets are validated here and appended by the caller,
// because they must follow every option.
func (s Scope) args() ([]string, error) {
	if err := checkNames("dataset", s.Targets...); err != nil {
		return nil, err
	}

	if s.Depth < 0 {
		return nil, fmt.Errorf("invalid zfs depth %d", s.Depth)
	}

	var args []string

	if s.Recursive {
		args = append(args, "-r")
	}

	if s.Depth > 0 {
		args = append(args, "-d", strconv.Itoa(s.Depth))
	}

	if len(s.Types) > 0 {
		types := make([]string, 0, len(s.Types))

		for _, datasetType := range s.Types {
			types = append(types, string(datasetType))
		}

		args = append(args, "-t", strings.Join(types, listSeparator))
	}

	return args, nil
}

func sortFlag(descending bool) string {
	if descending {
		return "-S"
	}

	return "-s"
}

func normalize(raw string) string {
	if raw == Unset {
		return ""
	}

	return raw
}

// splitLines splits scripted-mode output into lines of exactly width tab-separated fields.
// A line of any other shape fails the whole result: a silently dropped line would read as a dataset
// that does not exist.
func splitLines(out string, width int) ([][]string, error) {
	out = strings.TrimRight(out, lineSeparator)
	if out == "" {
		return nil, nil
	}

	lines := strings.Split(out, lineSeparator)
	rows := make([][]string, 0, len(lines))

	for _, line := range lines {
		fields := strings.Split(line, fieldSeparator)
		if len(fields) != width {
			return nil, fmt.Errorf("unexpected zfs output: %d fields instead of %d in line %q", len(fields), width, line)
		}

		rows = append(rows, fields)
	}

	return rows, nil
}

func parseRecords(out string, columns []string) ([]Record, error) {
	rows, err := splitLines(out, len(columns))
	if err != nil {
		return nil, err
	}

	index := make(map[string]int, len(columns))

	for i, column := range columns {
		index[column] = i
	}

	records := make([]Record, 0, len(rows))

	for _, fields := range rows {
		records = append(records, Record{index: index, fields: fields})
	}

	return records, nil
}

func parseProperties(out string) ([]Property, error) {
	rows, err := splitLines(out, len(getColumns))
	if err != nil {
		return nil, err
	}

	properties := make([]Property, 0, len(rows))

	for _, fields := range rows {
		properties = append(properties, Property{Dataset: fields[0], Name: fields[1], Raw: fields[2], Source: fields[3]})
	}

	return properties, nil
}

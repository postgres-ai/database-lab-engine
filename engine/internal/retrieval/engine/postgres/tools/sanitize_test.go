/*
2026 © Postgres.ai
*/

package tools

import (
	"encoding/csv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizePGOutput(t *testing.T) {
	raw := "pg_restore: error: COPY failed for table \"users\": ERROR:  duplicate key value violates unique constraint \"users_pkey\"\n" +
		"DETAIL:  Key (email)=(alice@secret.example.com) already exists.\n" +
		"CONTEXT:  COPY public.users, line 42: \"42\talice@secret.example.com\t$2a$10$hash\"\n" +
		"pg_restore: error: DETAIL: Failing row contains (1, bob@secret.example.com, ssn-123-45-6789).\n" +
		"CONTEXT: COPY users, line 7, column email: \"bob@secret.example.com\"\n" +
		"pg_restore: warning: errors ignored on restore: 1"

	got := SanitizePGOutput(raw)

	assert.Contains(t, got, `ERROR:  duplicate key value violates unique constraint "users_pkey"`)
	assert.Contains(t, got, "DETAIL:  <redacted>")
	assert.Contains(t, got, "CONTEXT:  <redacted>")
	assert.Contains(t, got, "CONTEXT: <redacted>")
	assert.Contains(t, got, "pg_restore: warning: errors ignored on restore: 1")

	assert.NotContains(t, got, "alice@secret.example.com")
	assert.NotContains(t, got, "$2a$10$hash")
	assert.NotContains(t, got, "bob@secret.example.com")
	assert.NotContains(t, got, "ssn-123-45-6789")
}

func TestSanitizePGOutput_Empty(t *testing.T) {
	assert.Equal(t, "", SanitizePGOutput(""))
}

func TestSanitizePGOutput_MultilineDetailContextAndErrorLiterals(t *testing.T) {
	raw := "ERROR:  invalid input syntax for type integer: \"alice-secret-ssn-123\"\n" +
		"DETAIL:  Failing row contains (1, \"line one secret\n" +
		"\n" +
		"  note info: line two secret continuation\n" +
		"\tline three secret continuation\").\n" +
		"HINT:  Check your input format.\n" +
		"CONTEXT:  JSON data, line 1: {\"ssn\":\"999-88-7777\"\n" +
		"COPY public.notes, line 9, column my col: \"first-line-secret\"\n" +
		"Command was: INSERT INTO users VALUES ('insert-secret@example.com', 'pw123');\n" +
		"STATEMENT:  INSERT INTO users VALUES ('stmt-secret@example.com');\n" +
		"\n" +
		"ERROR:  invalid input syntax for type uuid: \"multi-line-uuid-secret\n" +
		"uuid-continuation-secret\"\n" +
		"ERROR:  value \"huge-secret-999999\" is out of range for type integer\n" +
		"ERROR:  duplicate key value violates unique constraint \"users_pkey\""

	got := SanitizePGOutput(raw)

	assert.Contains(t, got, `ERROR:  invalid input syntax for type integer: "<redacted>"`)
	assert.Contains(t, got, "DETAIL:  <redacted>")
	assert.Contains(t, got, "HINT:  <redacted>")
	assert.Contains(t, got, "CONTEXT:  <redacted>")
	assert.Contains(t, got, `ERROR:  invalid input syntax for type uuid: "<redacted>"`)
	assert.Contains(t, got, `ERROR:  value "<redacted>" is out of range for type integer`)
	assert.Contains(t, got, `ERROR:  duplicate key value violates unique constraint "users_pkey"`)

	for _, leaked := range []string{
		"alice-secret-ssn-123",
		"line one secret",
		"line two secret continuation",
		"line three secret continuation",
		"999-88-7777",
		"first-line-secret",
		"insert-secret@example.com",
		"pw123",
		"stmt-secret@example.com",
		"multi-line-uuid-secret",
		"uuid-continuation-secret",
		"huge-secret-999999",
	} {
		assert.NotContains(t, got, leaked)
	}
}

func TestSummarizePGCSVLog(t *testing.T) {
	var tail strings.Builder
	tail.WriteString("partial record with secret\n")
	writer := csv.NewWriter(&tail)

	for _, state := range []string{"23505", "22P02"} {
		record := make([]string, 26)
		record[11], record[12] = "ERROR", state
		record[13] = `invalid input syntax: "secret"`
		record[14] = "user email: secret@example.com\ncontinued context"
		record[19] = "insert into users values ('secret')"
		require.NoError(t, writer.Write(record))
	}

	writer.Flush()
	require.NoError(t, writer.Error())
	tail.WriteString(`"incomplete secret`)

	assert.Equal(t, "ERROR 23505\nERROR 22P02", summarizePGCSVLog(tail.String()))
}

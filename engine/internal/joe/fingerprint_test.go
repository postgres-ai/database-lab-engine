/*
2026 © Postgres.ai
*/

package joe

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestJoeFingerprintDeterministic(t *testing.T) {
	q1 := `
		-- fetch recent user orders
		SELECT id, total_cents
		FROM orders
		WHERE user_id = 42 AND status = 'paid' AND total_cents > 100.50;
	`
	q2 := `/* nested /* comment */ ok */ select id, total_cents from orders where user_id = 9999 and status = 'refunded' and total_cents > 0.01`
	q3 := `select id, total_cents from orders where user_id = $1 and status = $$pending$$ and total_cents > 1e3;`
	q4 := `select id, total_cents from orders where user_id = 0x2a and status = E'it\'s ok' and total_cents > 5`
	q5 := `select id,total_cents from orders where user_id=42 and status='paid' and total_cents>100.50`

	fp1 := FingerprintQuery(q1)
	fp2 := FingerprintQuery(q2)
	fp3 := FingerprintQuery(q3)
	fp4 := FingerprintQuery(q4)
	fp5 := FingerprintQuery(q5)

	require.Len(t, fp1, 16)
	assert.Equal(t, fp1, fp2, "queries differing in comments, casing, whitespace, and literals must share fingerprint")
	assert.Equal(t, fp1, fp3, "dollar-quoted strings and positional parameters must normalize identically")
	assert.Equal(t, fp1, fp4, "hex and escape strings must normalize identically")
	assert.Equal(t, fp1, fp5, "queries differing only in operator/comma spacing must share fingerprint")

	// Different structure must produce a different fingerprint.
	fpOther := FingerprintQuery(`select id from accounts where user_id = 42`)
	assert.NotEqual(t, fp1, fpOther)

	// Identifiers containing digits must not be normalized into literals.
	assert.Equal(t, "select col1, col2 from tbl99 where col1 = ?", NormalizeQuery("SELECT col1, col2 FROM tbl99 WHERE col1 = 123"))

	// Quoted identifiers keep their exact casing.
	assert.Equal(t, `select "MyCol" from "Users" where id = ?`, NormalizeQuery(`SELECT "MyCol" FROM "Users" WHERE id = 7`))

	// Empty or comment-only input returns empty fingerprint.
	assert.Empty(t, FingerprintQuery("   -- only comment\n/* block */  "))
}

func TestJoeFingerprintOperatorSpacingNormalization(t *testing.T) {
	pairs := [][2]string{
		{"SELECT * FROM items WHERE id=1", "SELECT * FROM items WHERE id = 1"},
		{"SELECT * FROM items WHERE id =1", "SELECT * FROM items WHERE id= 1"},
		{"SELECT * FROM items WHERE price>=100 AND qty!=0", "SELECT * FROM items WHERE price >= 100 AND qty != 0"},
		{"SELECT * FROM items WHERE status<>'deleted'", "SELECT * FROM items WHERE status <> 'archived'"},
		{"SELECT payload->>'name' FROM docs WHERE id=5", "SELECT payload ->> 'title' FROM docs WHERE id = 99"},
		{"SELECT id::text FROM public.users WHERE id IN(1,2,3)", "SELECT id :: text FROM public.users WHERE id IN ( 4 , 5 , 6 )"},
		{"SELECT a+b*c FROM t WHERE x<=10", "SELECT a + b * c FROM t WHERE x <= 20"},
	}

	for _, pair := range pairs {
		assert.Equal(t, NormalizeQuery(pair[0]), NormalizeQuery(pair[1]), "normalized forms must match for %q vs %q", pair[0], pair[1])
		assert.Equal(t, FingerprintQuery(pair[0]), FingerprintQuery(pair[1]), "fingerprints must match for %q vs %q", pair[0], pair[1])
	}
}

func TestJoeBuildCloneDSN(t *testing.T) {
	t.Run("uses connStr and appends password when missing", func(t *testing.T) {
		dsn, err := BuildCloneDSN(&models.Clone{
			ID: "c1",
			DB: models.Database{
				ConnStr:  "host=127.0.0.1 port=6000 user=joe dbname=app",
				Password: "secret",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "host=127.0.0.1 port=6000 user=joe dbname=app password=secret", dsn)
	})

	t.Run("builds from discrete fields", func(t *testing.T) {
		dsn, err := BuildCloneDSN(&models.Clone{
			ID: "c2",
			DB: models.Database{
				Host:     "localhost",
				Port:     "6001",
				Username: "dblab",
				Password: "pw",
				DBName:   "prod",
			},
		})
		require.NoError(t, err)
		assert.Contains(t, dsn, "host=localhost")
		assert.Contains(t, dsn, "port=6001")
		assert.Contains(t, dsn, "user=dblab")
		assert.Contains(t, dsn, "password=pw")
		assert.Contains(t, dsn, "dbname=prod")
	})

	t.Run("rejects nil or empty clone DB", func(t *testing.T) {
		_, err := BuildCloneDSN(nil)
		require.Error(t, err)

		_, err = BuildCloneDSN(&models.Clone{ID: "empty"})
		require.Error(t, err)
	})
}

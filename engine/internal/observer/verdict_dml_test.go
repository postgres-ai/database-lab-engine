/*
2026 © Postgres.ai
*/

package observer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFindUnboundedDML(t *testing.T) {
	del := func(rel string) unboundedDML { return unboundedDML{command: dmlDelete, relation: rel} }
	upd := func(rel string) unboundedDML { return unboundedDML{command: dmlUpdate, relation: rel} }

	tests := []struct {
		name string
		sql  string
		want []unboundedDML
	}{
		{name: "delete without where", sql: "delete from users", want: []unboundedDML{del("users")}},
		{name: "delete with where", sql: "delete from users where id = 1"},
		{name: "delete only, qualified", sql: "DELETE FROM ONLY public.users", want: []unboundedDML{del("public.users")}},
		{name: "delete quoted target", sql: `delete from "Users"`, want: []unboundedDML{del(`"Users"`)}},
		{name: "delete using with where", sql: "delete from t using u where t.id = u.id"},
		{name: "delete where current of", sql: "delete from t where current of c"},
		{name: "delete returning without where", sql: "delete from t returning id", want: []unboundedDML{del("t")}},
		{name: "update without where", sql: "update users set active = false", want: []unboundedDML{upd("users")}},
		{name: "update with where", sql: "update users set active = false where id = 1"},
		{
			name: "where in a subquery does not bound the update",
			sql:  "update orders set total = (select sum(x) from items where items.order_id = orders.id)",
			want: []unboundedDML{upd("orders")},
		},
		{name: "update from with where", sql: "update t set a = u.a from u where t.id = u.id"},
		{name: "quoted where column is not a where clause", sql: `update t set "where" = 1`, want: []unboundedDML{upd("t")}},
		{
			name: "data-modifying cte without where",
			sql:  "with old as (delete from events returning *) insert into archive select * from old",
			want: []unboundedDML{del("events")},
		},
		{
			name: "data-modifying cte with where",
			sql:  "with old as (delete from events where ts < now() returning *) insert into archive select * from old",
		},
		{
			name: "where in a cte does not bound the primary statement",
			sql:  "with ids as (select id from users where banned) delete from sessions",
			want: []unboundedDML{del("sessions")},
		},
		{
			name: "primary statement after cte with where",
			sql:  "with ids as (select id from users) delete from sessions where user_id in (select id from ids)",
		},
		{
			name: "recursive cte with column list",
			sql:  "with recursive t(n) as (select 1) update counters set n = 0",
			want: []unboundedDML{upd("counters")},
		},
		{
			name: "materialized cte",
			sql:  "with d as materialized (delete from q returning id) select count(*) from d",
			want: []unboundedDML{del("q")},
		},
		{
			name: "not materialized cte",
			sql:  "with d as not materialized (update q set x = 1 returning id) select * from d",
			want: []unboundedDML{upd("q")},
		},
		{
			name: "cte and primary statement both unbounded",
			sql:  "with d as (delete from a returning id) delete from b",
			want: []unboundedDML{del("b"), del("a")},
		},
		{name: "select for update", sql: "select * from users for update"},
		{
			name: "on delete and on update actions",
			sql:  "alter table orders add constraint fk foreign key (user_id) references users (id) on delete cascade on update cascade",
		},
		{name: "on conflict do update", sql: "insert into t (id) values (1) on conflict (id) do update set x = excluded.x"},
		{name: "grant update and delete", sql: "grant update, delete on users to app"},
		{name: "trigger on update", sql: "create trigger trg before update on users for each row execute function f()"},
		{name: "rule action", sql: "create rule r as on delete to t do instead delete from log"},
		{name: "function body in dollar quotes", sql: "create function purge() returns void language sql as $$ delete from users $$"},
		{name: "create table as", sql: "create table t2 as (select * from t)"},
		{name: "keyword inside a string literal", sql: "insert into audit (note) values ('delete from users')"},
		{name: "empty statement", sql: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, findUnboundedDML(maskSQLStringsAndStripComments(tc.sql)))
		})
	}
}

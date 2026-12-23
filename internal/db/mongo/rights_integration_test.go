package mongo

import (
	"context"
	"testing"

	"manydb/internal/config"
)

// Somebody with rights on one collection only may not list them all.
func TestIntegrationUserOfOneCollection(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	exec(t, s, ctx, "db."+name+".insertOne({_id: 1})", 0)
	who := "u" + name
	exec(t, s, ctx, `db.adminCommand({createRole: "`+who+`", roles: [], privileges: [{resource: {db: "manydb", collection: "`+name+`"}, actions: ["find"]}]})`, 0)
	t.Cleanup(func() { _, _ = s.Exec(context.Background(), `db.adminCommand({dropRole: "`+who+`"})`, 0) })
	exec(t, s, ctx, `db.adminCommand({createUser: "`+who+`", pwd: "`+who+`", roles: ["`+who+`"]})`, 0)
	t.Cleanup(func() { _, _ = s.Exec(context.Background(), `db.adminCommand({dropUser: "`+who+`"})`, 0) })
	c, err := config.ParseURL(testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	c.User, c.Password = who, who
	u, err := driver{}.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if objs, err := u.Objects(ctx, ""); err != nil || len(objs) != 1 || objs[0].Name != name {
		t.Errorf("%v %v", objs, err)
	}
	if res, err := u.Exec(ctx, "show collections", 0); err != nil || len(res.Rows) != 1 {
		t.Errorf("show collections: %v %v", res, err)
	}
}

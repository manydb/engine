package db

import "testing"

func TestQualifyCreate(t *testing.T) {
	for _, c := range [][4]string{
		{"mysql", "b", "CREATE TABLE `t` (\n  `references` int COMMENT 'REFERENCES x',\n  `p` int,\n  CONSTRAINT `f` FOREIGN KEY (`p`) REFERENCES `p` (`id`),\n  CONSTRAINT `g` FOREIGN KEY (`p`) REFERENCES `o`.`p` (`id`)\n) ENGINE=InnoDB;",
			"CREATE TABLE `b`.`t` (\n  `references` int COMMENT 'REFERENCES x',\n  `p` int,\n  CONSTRAINT `f` FOREIGN KEY (`p`) REFERENCES `b`.`p` (`id`),\n  CONSTRAINT `g` FOREIGN KEY (`p`) REFERENCES `o`.`p` (`id`)\n) ENGINE=InnoDB;"},
		{"duckdb", "main", `CREATE TABLE "a b"(id INTEGER, FOREIGN KEY (id) REFERENCES Ünï(id));`, `CREATE TABLE "main"."a b"(id INTEGER, FOREIGN KEY (id) REFERENCES "main".Ünï(id));`},
		{"duckdb", "main", `CREATE UNIQUE INDEX "on" ON t(x);`, `CREATE UNIQUE INDEX "on" ON "main".t(x);`},
		{"duckdb", "shop", `CREATE INDEX i ON shop.t(x);`, `CREATE INDEX i ON shop.t(x);`},
		{"duckdb", "main", `CREATE VIEW v AS SELECT * FROM t;`, `CREATE VIEW "main".v AS SELECT * FROM t;`},
		{"snowflake", "S", "create or replace TABLE T (\n\tID NUMBER(38,0)\n);", "create or replace TABLE \"S\".T (\n\tID NUMBER(38,0)\n);"},
		{"mysql", "", "CREATE TABLE `t` (`a` int);", "CREATE TABLE `t` (`a` int);"},
	} {
		if got := QualifyCreate(c[0], c[2], c[1]); got != c[3] {
			t.Errorf("got  %s\nwant %s", got, c[3])
		}
	}
}

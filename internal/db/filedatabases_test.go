package db

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"
)

func TestNamedDatabases(t *testing.T) {
	const head = "-- MySQL dump 10.13  Distrib 8.4.13\n/*!40101 SET NAMES utf8mb4 */;\n"
	for _, c := range []struct{ dialect, text, want string }{
		// one database, as manydb makes it: nothing is chosen
		{"mysql", head + "DROP TABLE IF EXISTS `t`;\nCREATE TABLE `t` (`id` int);\nLOCK TABLES `t` WRITE;\nINSERT INTO `t` VALUES (1);\n", ""},
		{"mysql", "/*!50003 CREATE*/ /*!50017 DEFINER=`root`@`%`*/ /*!50003 TRIGGER `x` BEFORE INSERT ON `t` FOR EACH ROW SET NEW.id = 1 */;", ""},
		{"mysql", "ALTER DATABASE `a` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin ;\n", "a"},
		{"mysql", "alter schema a collate x;\nALTER DATABASE `default` COLLATE x;\nALTER /*!50003 DATABASE */ `b` COLLATE utf8mb4_bin;", "a,default,b"},
		{"mysql", "ALTER DATABASE CHARACTER SET utf8mb4 COLLATE utf8mb4_bin ;\nALTER SCHEMA DEFAULT COLLATE utf8mb4_bin;\nDELIMITER ;;\nCREATE PROCEDURE p()\nBEGIN\n  SELECT 1;\n  SELECT 2;\nEND ;;\nDELIMITER ;\n", ""},
		// --databases, --all-databases, --add-drop-database
		{"mysql", head + "\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `a` /*!40100 DEFAULT CHARACTER SET utf8mb4 */ /*!80016 DEFAULT ENCRYPTION='N' */;\n\nUSE `a`;\nCREATE TABLE t (id int);\n", "a"},
		{"mysql", "/*!40000 DROP DATABASE IF EXISTS `a`*/;\nCREATE DATABASE `a`;\nUSE `b``c`;", "a,b`c"},
		{"mysql", "use a\nCREATE TABLE t (id int);\n", "a"},
		{"mysql", "-- x\n/* y */ USE/**/a ;", "a"},
		{"mysql", "USE`a`;", "a"},
		{"mysql", "DELIMITER ;;\nUSE a;;\nDELIMITER ;\nUSE b;", "a,b"},
		{"mysql", "\\u a\nconnect b\nselect 1;", "a"}, // the first is enough to know
		{"mysql", "CREATE OR REPLACE SCHEMA a;", "a"},
		// a name in front of the table
		{"mysql", "INSERT INTO `a`.`t` VALUES (1);\nDROP TABLE IF EXISTS b.t;\nCREATE TABLE IF NOT EXISTS c . t (id int);\nTRUNCATE d.t;\nDELETE FROM e.t;\nUPDATE f.t SET x = 1;", "a,b,c,d,e,f"},
		{"mysql", "INSERT INTO t SELECT * FROM a.t;\nINSERT INTO t VALUES (1.5);\nINSERT INTO t (`x`) VALUES ('a.b');\nCREATE TABLE t (x decimal(1.0));\nSELECT * FROM a.t;", ""},
		// no statement
		{"mysql", "INSERT INTO t VALUES ('\nUSE a;\n', 'it\\'s;\nUSE b;', \"\nUSE c;\n\");\n-- USE d;\n# USE e;\n/* USE f; */\nCREATE TABLE `USE g;` (`use` int);\nSELECT 'CREATE DATABASE h';", ""},

		{"postgres", "\\restrict abc\nSET x = 0;\nCREATE TABLE public.t (id int);\nCREATE SCHEMA s;\n\\unrestrict abc\n", ""},
		{"postgres", "\\restrict abc\n\nCREATE DATABASE a WITH TEMPLATE = template0;\nALTER DATABASE a OWNER TO u;\n\\unrestrict abc\n\\connect a\n\\restrict abc\n\nSET x = 0;\nCREATE TABLE t (id int);\n", "a"},
		{"postgres", "DROP DATABASE IF EXISTS Aa;\nCREATE DATABASE \"B\"\"b\";\n\\connect -reuse-previous=on \"dbname='we ir\\'d'\"\n", "aa,B\"b,we ir'd"},
		{"postgres", "\\c\n\\c - bob\n\\cd /x\n\\conninfo\n\\echo it's\n\\c a\n\\echo it's\n", "a"},
		{"postgres", "\\c a - other.host 5432\n\\c postgres://u:secret@h/x\n\\c \"host=h password=secret\"", "a on other.host,what a connection string names"},
		{"postgres", "SELECT 'CREATE DATABASE x' WHERE true \\gexec\n\\c a;\nSELECT 1;", "a"},
		{"postgres", "COPY public.t (a, b) FROM stdin;\n1\tit's\n\\N\t\"\n\\c data\n$$\n\\.\n\nSELECT 1;\n\\connect a\n", "a"},
		{"postgres", "COPY t FROM stdin;\n\\.\n\\copy t from stdin\n\\c data\n\\.\n\\c a", "a"},
		{"postgres", "INSERT INTO t VALUES ('\n\\c a\n', E'\\'\n\\c b\n', $$\n\\c c\n$$); -- \\c d\n/* \\c e */ SELECT \"\\c f\";\nCREATE FUNCTION f() RETURNS int LANGUAGE sql AS $_$ SELECT '\\c g'; $_$;", ""},
		{"postgres", "INSERT INTO a.t VALUES (1);", ""}, // a schema
	} {
		// read at once, and after so much text that each statement meets the end of a part somewhere
		for _, pad := range []int{0, 4000, 4060, 4090, 70000} {
			text := strings.Repeat("-- x\n", pad/5) + c.text
			got, err := NamedDatabases(context.Background(), iotest.HalfReader(strings.NewReader(text)), c.dialect)
			if err != nil || strings.Join(got, ",") != c.want {
				t.Errorf("%s, %d before\n%s\n= %q %v, want %q", c.dialect, pad, c.text, got, err, c.want)
			}
		}
	}
}

// The parts a long file is read in must not hide a statement, whatever they cut.
func TestNamedDatabasesInParts(t *testing.T) {
	big := "INSERT INTO `t` VALUES ('" + strings.Repeat("it\\'s; USE x;\n", 1<<18) + "');\n" // 3.6 MB
	my := strings.Repeat("INSERT INTO `t` VALUES (1,'a;\nUSE x;\n');\n", 3000)
	if got, err := NamedDatabases(context.Background(), strings.NewReader(my+big+my+"USE `a`;\n"+my), "mysql"); err != nil || fmt.Sprint(got) != "[a]" {
		t.Errorf("mysql: %q %v", got, err)
	}
	rows := "COPY t FROM stdin;\n" + strings.Repeat("it's\t$$\n\\c x\n", 9000) + "\\.\n\n"
	pg := strings.Repeat("CREATE TABLE t (a text DEFAULT 'x;');\nCOPY t FROM stdin;\n1\t'\n\\.\n\n", 2000)
	if got, err := NamedDatabases(context.Background(), strings.NewReader(pg+rows+"\\connect a\n"+rows+pg), "postgres"); err != nil || fmt.Sprint(got) != "[a]" {
		t.Errorf("postgres: %q %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NamedDatabases(ctx, strings.NewReader(my), "mysql"); err == nil {
		t.Error("a cancelled read goes on")
	}
}

func BenchmarkNamedDatabases(b *testing.B) {
	row := "(1,'some name','it\\'s a note; with text','2026-12-24 00:00:00',12.5,NULL),"
	for name, c := range map[string]struct{ dialect, text string }{
		"mysqldump":  {"mysql", strings.Repeat("INSERT INTO `t` VALUES "+strings.Repeat(row, 10000)+"(1);\n", 40)},
		"one-by-one": {"mysql", strings.Repeat("INSERT INTO `t` VALUES "+row+"(1);\n", 200000)},
		"pg_dump":    {"postgres", "COPY t FROM stdin;\n" + strings.Repeat("1\tsome name\tit's a note; with text\t2026-12-24 00:00:00\t12.5\t\\N\n", 400000) + "\\.\n"},
		"pg inserts": {"postgres", strings.Repeat("INSERT INTO t VALUES (1,'some name','it''s a note; with text','2026-12-24 00:00:00',12.5,NULL);\n", 200000)},
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(c.text)))
			for b.Loop() {
				if got, err := NamedDatabases(context.Background(), strings.NewReader(c.text), c.dialect); err != nil || got != nil {
					b.Fatal(got, err)
				}
			}
		})
	}
}

package mssql

import (
	"context"
	"fmt"
	"strings"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// checks and rest are what a schema diff reads besides columns, indexes and foreign keys, see db.CheckReader and db.SchemaRester.
func checks(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Check, error) {
	res, err := s.Q(ctx, "SELECT name, definition FROM sys.check_constraints WHERE parent_object_id = OBJECT_ID(@p1) ORDER BY name", oid(ref))
	if err != nil {
		return nil, fmt.Errorf("CHECK constraints of %s: %w", ref.Name, err)
	}
	out := make([]db.Check, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = db.Check{Name: sqlbase.Str(r[0]), Def: "CHECK " + sqlbase.Str(r[1])}
	}
	return out, nil
}

var restQueries = [][2]string{
	{"views", `SELECT '', o.name, m.definition FROM sys.objects o LEFT JOIN sys.sql_modules m ON m.object_id = o.object_id WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type = 'V' AND o.is_ms_shipped = 0`},
	{"functions and procedures", `SELECT '', o.name, COALESCE(m.definition, o.type_desc COLLATE DATABASE_DEFAULT) FROM sys.objects o LEFT JOIN sys.sql_modules m ON m.object_id = o.object_id WHERE o.schema_id = SCHEMA_ID(@p1) AND o.type IN ('P', 'FN', 'IF', 'TF', 'PC', 'FS', 'FT', 'AF') AND o.is_ms_shipped = 0`},
	{"triggers", `SELECT p.name, t.name, CONCAT(COALESCE(m.definition, 'encrypted'), CASE WHEN t.is_disabled = 1 THEN ' DISABLED' END) FROM sys.triggers t JOIN sys.objects p ON p.object_id = t.parent_id LEFT JOIN sys.sql_modules m ON m.object_id = t.object_id WHERE p.schema_id = SCHEMA_ID(@p1) AND p.type = 'U'`},
	{"sequences", `SELECT '', q.name, CONCAT(TYPE_NAME(q.user_type_id), ' START ', CAST(q.start_value AS bigint), ' INCREMENT ', CAST(q.increment AS bigint), ' MIN ', CAST(q.minimum_value AS bigint), ' MAX ', CAST(q.maximum_value AS bigint), ' CYCLE ', q.is_cycling, ' CACHE ', q.cache_size) FROM sys.sequences q WHERE q.schema_id = SCHEMA_ID(@p1)`},
	{"types", `SELECT '', t.name, CONCAT(TYPE_NAME(t.system_type_id), ' ', t.max_length, ' ', t.precision, ' ', t.scale, ' ', t.is_nullable, ' ', t.is_table_type) FROM sys.types t WHERE t.schema_id = SCHEMA_ID(@p1) AND t.is_user_defined = 1`},
	{"synonyms", `SELECT '', y.name, y.base_object_name FROM sys.synonyms y WHERE y.schema_id = SCHEMA_ID(@p1)`},
	{"index settings", `SELECT t.name, i.name, CONCAT_WS(', ', CASE WHEN i.type NOT IN (1, 2) THEN i.type_desc COLLATE DATABASE_DEFAULT WHEN i.is_primary_key = 1 AND i.type = 2 THEN 'NONCLUSTERED' WHEN i.is_primary_key = 0 AND i.is_unique_constraint = 0 AND i.type = 1 THEN 'CLUSTERED' END,
				(SELECT 'DESC ' + STRING_AGG(c.name, ' ') WITHIN GROUP (ORDER BY ic.key_ordinal) FROM sys.index_columns ic JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id WHERE ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.is_descending_key = 1),
				(SELECT 'INCLUDE ' + STRING_AGG(c.name, ' ') WITHIN GROUP (ORDER BY c.name) FROM sys.index_columns ic JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id WHERE ic.object_id = i.object_id AND ic.index_id = i.index_id AND ic.is_included_column = 1),
				CASE WHEN i.fill_factor > 0 THEN CONCAT('FILLFACTOR ', i.fill_factor) END, CASE WHEN i.is_disabled = 1 THEN 'DISABLED' END, CASE WHEN i.ignore_dup_key = 1 THEN 'IGNORE_DUP_KEY' END)
			FROM sys.indexes i JOIN sys.tables t ON t.object_id = i.object_id WHERE t.schema_id = SCHEMA_ID(@p1) AND i.name IS NOT NULL AND i.is_hypothetical = 0`},
	{"constraint settings", `SELECT t.name, k.name, k.def FROM (SELECT parent_object_id, name, CONCAT_WS(', ', CASE WHEN is_disabled = 1 THEN 'DISABLED' WHEN is_not_trusted = 1 THEN 'not checked for the rows that were there' END, CASE WHEN is_not_for_replication = 1 THEN 'NOT FOR REPLICATION' END) AS def FROM sys.foreign_keys
			UNION ALL SELECT parent_object_id, name, CONCAT_WS(', ', CASE WHEN is_disabled = 1 THEN 'DISABLED' WHEN is_not_trusted = 1 THEN 'not checked for the rows that were there' END, CASE WHEN is_not_for_replication = 1 THEN 'NOT FOR REPLICATION' END) FROM sys.check_constraints) k JOIN sys.tables t ON t.object_id = k.parent_object_id WHERE t.schema_id = SCHEMA_ID(@p1)`},
	{"table settings", `SELECT t.name, '', CONCAT_WS(', ', CASE WHEN t.temporal_type > 0 THEN t.temporal_type_desc COLLATE DATABASE_DEFAULT END, CASE WHEN t.is_memory_optimized = 1 THEN 'MEMORY_OPTIMIZED' END, (SELECT MAX(p.data_compression_desc) COLLATE DATABASE_DEFAULT + ' compression' FROM sys.partitions p WHERE p.object_id = t.object_id AND p.index_id IN (0, 1) AND p.data_compression > 0),
				(SELECT 'on ' + MAX(d.name) FROM sys.indexes i JOIN sys.data_spaces d ON d.data_space_id = i.data_space_id WHERE i.object_id = t.object_id AND i.index_id IN (0, 1) AND d.is_default = 0),
				(SELECT 'description ' + CAST(e.value AS nvarchar(2000)) FROM sys.extended_properties e WHERE e.class = 1 AND e.major_id = t.object_id AND e.minor_id = 0 AND e.name = 'MS_Description')) FROM sys.tables t WHERE t.schema_id = SCHEMA_ID(@p1)`},
	{"column settings", `SELECT t.name, c.name, 'description ' + CAST(e.value AS nvarchar(2000)) FROM sys.extended_properties e JOIN sys.tables t ON t.object_id = e.major_id JOIN sys.columns c ON c.object_id = t.object_id AND c.column_id = e.minor_id WHERE e.class = 1 AND e.name = 'MS_Description' AND t.schema_id = SCHEMA_ID(@p1)`},
}

func rest(ctx context.Context, s *sqlbase.Session, schema string) (*db.SchemaRest, error) {
	out := &db.SchemaRest{NotCompared: []string{"owners and permissions", "security policies", "the names of defaults", "extended properties but MS_Description", "PERSISTED of computed columns", "statistics", "full-text indexes"}}
	for _, q := range restQueries {
		res, err := s.Q(ctx, q[1]+" ORDER BY 1, 2", schema)
		if err != nil {
			return nil, fmt.Errorf("%s of schema %s: %w", q[0], schema, err)
		}
		for _, r := range res.Rows {
			o := db.SchemaObject{Kind: q[0], Table: sqlbase.Str(r[0]), Name: sqlbase.Str(r[1]), Setting: strings.HasSuffix(q[0], " settings")}
			if o.Def = strings.TrimSpace(sqlbase.Str(r[2])); r[2] == nil && !o.Setting {
				o.Def = "encrypted"
			}
			out.Objects = append(out.Objects, o)
		}
	}
	return out, nil
}

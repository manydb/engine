package mcp

// howToRead says how to get what an answer left out: advice an agent can follow as it stands, "" where there is none.
type howToRead struct {
	rows  string // the other rows: "… : ask for the others " + rows
	value string // the rest of a long value: "… : read it in parts " + value
}

// adviceFor is by dialect, because LIMIT, OFFSET and substr() are not in all of them, and substr() takes text only in most.
func adviceFor(dialect string) howToRead {
	const limit = "with LIMIT and OFFSET or a condition, or select fewer columns"
	const fetch = "with ORDER BY … OFFSET 20 ROWS FETCH NEXT 20 ROWS ONLY or a condition, or select fewer columns"
	switch dialect {
	case "postgres":
		return howToRead{limit, "with substr(col::text, 1, 60000), which works for json and arrays too"}
	case "mysql", "sqlite":
		return howToRead{limit, "with substr(col, 1, 60000)"}
	case "clickhouse":
		return howToRead{limit, "with substring(toString(col), 1, 60000), or a list with arraySlice(col, 1, 100)"}
	case "duckdb":
		return howToRead{limit, "with substr(CAST(col AS VARCHAR), 1, 60000), or a list with col[1:100]"}
	case "snowflake":
		return howToRead{limit, "with substr(col::string, 1, 60000)"}
	case "bigquery":
		return howToRead{limit, "with SUBSTR(col, 1, 60000), or SUBSTR(TO_JSON_STRING(col), 1, 60000) when it is not text or bytes"}
	case "athena":
		return howToRead{"with OFFSET 20 LIMIT 20 or a condition, or select fewer columns", "with substr(col, 1, 60000), or substr(json_format(CAST(col AS JSON)), 1, 60000) when it is not text or bytes"}
	case "mssql":
		return howToRead{fetch, "with SUBSTRING(col, 1, 60000), or SUBSTRING(CAST(col AS nvarchar(max)), 1, 60000) when it is xml"}
	case "oracle":
		return howToRead{fetch, "with SUBSTR(col, 1, 4000), or DBMS_LOB.SUBSTR(col, 2000, 1) when it is a BLOB"}
	case "redis":
		return howToRead{"with a range, such as LRANGE key 20 39 or ZRANGE key 20 39, or with HSCAN, SSCAN or SCAN and its cursor", "with GETRANGE key 65536 131071 when it is a string key"}
	case "mongo":
		return howToRead{"with $skip and $limit in a pipeline, .skip(20).limit(20) after find(), or a condition, or ask for fewer fields", "in a $project stage, a text with $substrCP: [\"$field\", 0, 60000] and a list with $slice: [\"$field\", 0, 100]"}
	case "cql":
		return howToRead{"with a condition on the key, or select fewer columns", ""}
	case "partiql":
		return howToRead{"with a condition on the key, or select fewer attributes", ""}
	case "elasticsearch":
		return howToRead{"with from and size in a search, or a condition, or ask for fewer fields", ""}
	case "influxql":
		return howToRead{limit, ""}
	case "influxsql":
		return howToRead{limit, "with substr(col, 1, 60000)"}
	}
	return howToRead{}
}

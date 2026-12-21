// Engine logos are Simple Icons (CC0) in public/logos, drawn as masks so they take any colour. color: the logo in
// the hero strip; body: the engine's capsule in the engines panel. mark: the letters shown in place of a logo for the
// engines Simple Icons has none for (it dropped Microsoft's, Oracle's and Amazon's marks at their request); put a
// logo in public/logos and give it a slug to replace them.
export const ENGINES: { name: string; slug?: string; mark?: string; body: string; color: string }[] = [
  { name: 'PostgreSQL', slug: 'postgresql', body: '#5f87ea', color: '#6d8fe8' },
  { name: 'MySQL', slug: 'mysql', body: '#3fa3b6', color: '#5d97c9' },
  { name: 'MariaDB', slug: 'mariadb', body: '#c7775a', color: '#c98a5f' },
  { name: 'SQL Server', mark: 'SQL', body: '#c45a63', color: '#e06b72' },
  { name: 'Oracle', mark: 'ORA', body: '#b8574f', color: '#f0584c' },
  { name: 'SQLite', slug: 'sqlite', body: '#3f86b8', color: '#4fa3d1' },
  { name: 'ClickHouse', slug: 'clickhouse', body: '#cfa63d', color: '#f5d63d' },
  { name: 'CockroachDB', slug: 'cockroachlabs', body: '#7a5af0', color: '#8f6bff' },
  { name: 'Cassandra', slug: 'apachecassandra', body: '#7d8ef0', color: '#4fb3d9' },
  { name: 'DuckDB', slug: 'duckdb', body: '#c9b23a', color: '#fff000' },
  { name: 'Snowflake', slug: 'snowflake', body: '#3aa3d6', color: '#29b5e8' },
  { name: 'DynamoDB', slug: 'amazondynamodb', body: '#9a7cec', color: '#7d8cf0' },
  { name: 'BigQuery', slug: 'googlebigquery', body: '#5b86e0', color: '#669df6' },
  { name: 'Turso', slug: 'turso', body: '#3fb8a0', color: '#4ff8d2' },
  { name: 'Redis', slug: 'redis', body: '#e0605c', color: '#ff5a4e' },
  { name: 'Athena', mark: 'ATH', body: '#8a6be0', color: '#a58cf0' },
  { name: 'Elasticsearch', slug: 'elasticsearch', body: '#3fa79a', color: '#3fbfb0' },
  { name: 'MongoDB', slug: 'mongodb', body: '#58a957', color: '#5fbf5a' },
  { name: 'Cloudflare D1', slug: 'cloudflare', body: '#e08a3c', color: '#f38020' },
  { name: 'InfluxDB', slug: 'influxdb', body: '#5a78d8', color: '#22adf6' },
  { name: 'libSQL', mark: 'lib', body: '#5d7bd6', color: '#7d9bf0' },
]

export const GH = 'https://github.com/outofmemry/manydb'
export const DOCS = 'https://outofmemry.github.io/manydb/'
export const BREW = 'brew install --HEAD outofmemry/tap/manydb'

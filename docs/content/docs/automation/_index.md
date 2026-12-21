---
title: AI and automation
weight: 11
---

manydb can work with other programs as well as with you: an AI assistant tab that writes SQL for the open
database, an MCP server that lets coding agents list connections and run queries under token scopes and your
approval, plugins that add your own commands (an external program or a JavaScript file), and a command line for
scripts, completion and bug reports. Each page covers the terminal and the browser.

{{< cards >}}
  {{< card link="ai-assistant" title="AI assistant" subtitle="Chat with Anthropic or an OpenAI-compatible model (Ollama), @table definitions, run the SQL it writes, chat history." >}}
  {{< card link="mcp-server" title="MCP server" subtitle="--mcp over stdio or HTTP with tokens and scopes, read-only enforcement, the approval sheet, the activity log." >}}
  {{< card link="plugins" title="Plugins" subtitle="Command plugins fed JSON on stdin, JavaScript plugins with query/copy/open/notify/sql, shortcuts and contexts." >}}
  {{< card link="cli" title="Command line" subtitle="Every flag, the connection argument, completion scripts, -bugreport, environment variables, exit codes." >}}
{{< /cards >}}

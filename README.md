# mcpcheck

[![CI](https://github.com/zips/mcpcheck/actions/workflows/ci.yml/badge.svg)](https://github.com/zips/mcpcheck/actions/workflows/ci.yml)

Test an MCP server from the command line, before you plug it into an agent.

mcpcheck starts your server, performs the same handshake a client does, and shows what a model will actually see: every tool, its parameters, the problems in its definition, and how many tokens the tool list adds to every request. It can also call a tool and print the answer. One binary, written in Go, no dependencies.

```console
$ mcpcheck -- npx -y github:zips/memory-mcp
memory-mcp 0.1.0
  protocol 2025-11-25, started in 1313 ms, offers: tools

  remember         194 tokens  (tags?, text)
  recall           189 tokens  (limit?, query, tag?)
  list_memories    117 tokens  (limit?, tag?)
  forget           126 tokens  (id)

  4 tools, about 626 tokens of context in every request

0 errors, 0 warnings
```

## Install

```bash
go install github.com/zips/mcpcheck@latest
```

## Use

Put the command that starts your server after `--`:

```bash
mcpcheck -- node build/server.js
mcpcheck -- python -m my_server
mcpcheck --call recall --args '{"query": "deploy"}' -- npx -y github:zips/memory-mcp
mcpcheck --json --strict -- ./my-server      # for CI
```

| Option | Meaning |
| --- | --- |
| `--call TOOL` | After the checks, call this tool and print the result |
| `--args JSON` | Arguments for `--call`, as a JSON object. Default `{}` |
| `--json` | Print the whole report as JSON |
| `--strict` | Exit 1 on warnings too |
| `--timeout 30s` | How long to wait for each answer |

Exit code 0 means no errors, 1 means errors were found or the server failed, 2 means the command line was wrong.

## What it checks

Errors, which break clients:

- A tool with no name, a name outside the 1 to 128 characters of `A-Z a-z 0-9 _ - .` the specification allows, or two tools with the same name
- `inputSchema` missing, not an object, or without `"type": "object"`
- A `required` parameter that is not defined in `properties`
- A tool call that comes back with `isError: true`

Warnings, which make models use your tools badly:

- No description, or one too short to say when to use the tool
- Parameters with no description or no type
- Names that are valid but that some model APIs refuse (longer than 64 characters, or containing a dot)
- A server that does not declare the `tools` capability, or lists no tools

And the failures that are hardest to see from inside an agent, each with a plain message:

```console
$ mcpcheck -- node server.js
mcpcheck: the server wrote something that is not JSON to standard output: "Server listening on stdio..." (logs belong on standard error)
```

The same goes for a server that never answers, exits early, or returns an error to `tools/list`.

## Limits

- It speaks the stdio transport only. Servers reached over HTTP are not covered.
- Token counts are an estimate (about four characters per token) of the tool definitions, good for comparing servers and spotting a bloated one, not for billing.
- It checks the structure of each schema, not every JSON Schema keyword.
- Tools only. Prompts and resources are listed under "offers" but not inspected.
- `--call` runs your tool for real. Point it at something safe.

## Develop

```bash
go vet ./...
go test -race ./...
```

MIT licensed.

---
title: Snippets and libraries
description: Declaring snippets and libraries on disk for the HTTP renderer, and how imports resolve.
tags: [snippets, libraries, imports]
---

In renderer mode you declare snippets and libraries on disk through command-line
flags. A snippet becomes reachable at the
[rendering endpoint](/rendering/rendering-endpoint/); a library is importable by any
snippet.

## Directory snippets

Point `--snippet-directory` at a directory whose subdirectories each hold a
`main.jsonnet`. Each subdirectory name becomes a snippet name:

```shell
./jaas --snippet-directory examples/snippets/dashboards
curl http://127.0.0.1:8080/jsonnet/example1
```

Given this layout, `example1` resolves to
`examples/snippets/dashboards/example1/main.jsonnet`:

```text
examples/snippets/dashboards
├── example1
│   └── main.jsonnet
├── tla-example
│   └── main.jsonnet
└── multi-tla
    └── main.jsonnet
```

## File snippets

Point `--snippet` at an individual Jsonnet file. The file path becomes the
snippet name:

```shell
./jaas --snippet examples/snippets/example.jsonnet
curl http://127.0.0.1:8080/jsonnet/examples/snippets/example.jsonnet
```

The snippet name is the path without `./` segments, repeated slashes and the
leading `/`, so an absolute path follows the endpoint directly:

```shell
./jaas --snippet /etc/jaas/a.jsonnet
curl http://127.0.0.1:8080/jsonnet/etc/jaas/a.jsonnet
```

Two different values that lead to the same snippet name, such as `/a.jsonnet` and
`a.jsonnet`, stop JaaS at startup with exit code 2, as does a value that names no
file, such as `/` or `.`.

A path that starts with `../` is reachable only with its dots escaped, as in
`/jsonnet/%2E%2E/x.jsonnet`, because the server resolves a plain `..` before it
looks up the snippet. Use an absolute path for such a file instead.

Both `--snippet` and `--snippet-directory` are repeatable, so one process serves
several roots:

```shell
./jaas \
  --snippet-directory examples/snippets/dashboards \
  --snippet examples/snippets/example.jsonnet
```

## Libraries

Point `--library-path` at a directory that holds importable Jsonnet libraries. A
snippet imports a library by its path under that directory:

```text
examples/libraries
├── examplonet
│   └── main.libsonnet
└── text
    └── welcome.txt
```

```shell
./jaas \
  --snippet-directory examples/snippets/dashboards \
  --library-path examples/libraries
```

A snippet then imports the library with a string-literal path:

```jsonnet
local examplonet = import 'examplonet/main.libsonnet';

{
  person1: {
    name: examplonet.standard,
    welcome: 'Hello ' + self.name + '!',
  },
}
```

`--library-path` is repeatable. When the same import path matches under more than
one library directory, the rightmost matching directory wins — list the override
directory last.

## Embedding non-Jsonnet files

Use `importstr` to pull the raw contents of a file under a library path into a
snippet as a string. The `embed-text` example reads a text file from the
`text/` library:

```jsonnet
{
  banner: importstr 'text/welcome.txt',
  length: std.length(self.banner),
}
```

Any file reachable under a `--library-path` directory or the snippet's own
directory can be `import`-ed or `importstr`-ed by any snippet. Scope these
directories tightly — see
[Evaluation and security](/rendering/evaluation-and-security/).

For the operator-side equivalent — `JsonnetLibrary` CRDs and OCI-mounted shared
libraries — see [Jsonnet libraries](/rendering/jsonnet-libraries/).

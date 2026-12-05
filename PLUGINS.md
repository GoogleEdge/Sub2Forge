# Sub2API Ops plugin packages

A plugin is a ZIP containing exactly one root manifest, named `manifest.json` or `manifest.yaml`, and the files referenced by that manifest. Package limits are 8 MiB compressed, 24 MiB expanded, and 2,000 archive entries. Absolute paths, traversals, symlinks and case-insensitive duplicate entries are rejected.

```yaml
id: example-admin-note
name: Example admin note
version: 1.0.0
author: Example contributor
upstream: ">= 0.2.25, < 0.3.0"
priority: 20
dependencies: {}
after: []
conflicts: []
rollback_safe: false
config_schema:
  greeting:
    type: text
    label: Greeting
operations:
  - type: add
    file: files/ADMIN-NOTE.md
    target: docs/ADMIN-NOTE.md
```

The manifest uses semantic versions and constraints. Required dependencies run first. `after` adds ordering when the referenced plugin is present. Lower priorities run first when multiple plugins are ready. Plugin IDs break remaining ties. The resolver stops on a dependency or order cycle, mutually exclusive selections, and source writes that overlap between packages. Conflicts are checked conservatively at the file and path level.

| Operation | Inputs | Behavior |
| --- | --- | --- |
| `patch` | `file` | Applies a Git patch relative to the upstream root. |
| `add` | `file`, `target` | Adds a new source file. |
| `replace` | `file`, `target` | Replaces an existing source file. |
| `transform` | `file` | Reads a JSON or YAML list of `path`, `find`, `replace`, and positive `count`. Fails when the anchor count differs. |
| `shell` | `file` | Invokes the script with POSIX shell in the pinned sandbox image. |
| `python` | `file` | Invokes the script with Python in the pinned sandbox image. Structural source transforms can use the standard AST library or a vetted sandbox image with additional parsers. |

Use relative file paths or explicit `/source` and `/plugin` paths in scripts. Plugins execute in manifest order. A script sees a read-only package, a writable checkout, a small temporary filesystem, and the tools preinstalled in the sandbox image. Build-time scripts receive no production configuration, deployment credentials or network connectivity. The later Docker build can fetch public compilation dependencies. Its runner has no package-write or deployment permissions.

The installed plugin policy controls upstream constraint failures, missing dependencies and operation failures. Strict plugins block the build. Permissive plugins can be excluded and the build replays from clean source. A strict dependent on an excluded plugin still blocks the build. Source conflicts stop the build under either policy. Compilation and structural checks establish build compatibility. Review runtime behavior separately.

Supported schema types are `text`, `number`, `switch`, `select` with `options`, `password`, and `structured`. Runtime settings reach the application through `/etc/sub2api-ops/plugins/<id>.json`. Plugins can reread these atomically updated files for hot reload. Custom Sub2API admin pages can be added through ordinary source modifications. Database schemas and data remain after plugin removal. Design explicit migrations and reversibility, and set `rollback_safe: true` only after verifying that the plugin introduces no irreversible startup or write behavior.

New packages install disabled with strict policy. Each ID and version identifies one immutable ZIP digest. Upload a higher version to modify a package or select an earlier retained version. Keep credentials out of ZIPs and source patches. A deployed source plugin runs inside the gateway application and inherits its ability to access gateway data and credentials, so review plugin authors and source before enabling deployment.

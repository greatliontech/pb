# pb — module file

The module file (`pb.yaml`, defined as a term in `module-archive.md`)
declares a module: its identity, dependencies and optional local directory
replacements for local development. Identity and dependencies travel to
consumers as the distribution contract; local replacements have authority when
the module is an active main module, alone or in a workspace. Tool behavior (generation,
lint and trust policy) remains in separate files.

**declared dependency** (term): An entry in a module file's `deps` map: a
module path mapped to the minimum version of that module the declaring
module requires.

## Schema

**REQ-modfile-schema** (wire): A module file MUST contain exactly the
top-level key `module`, a string module path; optionally `deps`, a non-empty map
from module path to version string; and optionally `replace`, a non-empty map
from module path to a local directory string. A directory is a forward-slash
absolute path (including a Windows drive or UNC path), or a relative path written
as `.`, `..`, or with an explicit `./` or `../` prefix;
backslashes, carriage returns, newlines and NUL are refused. No other keys exist.

**REQ-modfile-acceptance** (wire): Parsing MUST accept any YAML spelling
that yields the declared facts unambiguously and reject everything else:
key order, quoting, and line-ending variants are accepted and normalized
by canonical re-emission; merge keys, anchors, aliases, tags, and
non-string mapping keys are rejected anywhere in the document — their
expansion differs across YAML implementations, and a file in the
archive's contract role reads identically everywhere or not at all.

**REQ-modfile-identity** (invariant): The `module` value MUST equal the
module path under which the file's module is required and fetched. An explicit
published replacement permits either the required module path or the actual
replacement source path under workspace.md REQ-work-replace; unrelated declared
identities still fail. Verification, provenance and acceptance always identify
the actual acquired source pair, including when its declaration retains the
replaced module's name.

**REQ-modfile-versions** (wire): Each `deps` value MUST be a tagged
release version (`vX.Y.Z`, optionally with a prerelease suffix) or a
pseudo-version.

**REQ-modfile-replacements** (behavior): Without a governing workspace, the
standalone root's `replace` entries MUST redirect requested dependency content
to the named directories. Relative paths resolve from that root's `pb.yaml`;
absolute paths retain their native location, including a different filesystem
volume. Sibling directories are allowed. Each directory reached through dependency
resolution MUST contain a valid module declaration; its sources and dependency
declarations supply the replaced module. Replacement declarations and composition
conflicts are validated eagerly, but an unused replacement does not require its
directory or manifest to exist and does not introduce a dependency.
Replacing the active root's identity or its directory is refused. A replacement
does not introduce a dependency, make the directory an owned checking/generation
target, or activate its authoring configuration. The original version requirement
remains declared. Tidy MUST preserve replacements when reconciling dependencies.

Fetched modules and local replacement modules MUST NOT lend their own replacement
declarations to the consumer. Under an explicit workspace, participating main
modules contribute replacements under workspace.md REQ-work-replace-composition;
workfile overrides take precedence. A member's relative paths retain that
member module file as their anchor.
These local directives MUST NOT move the root's policy, generation configuration
or acceptance records. Existing directory-replacement acquisition/reporting
semantics apply: local content is neither fetched nor pinned, and reports name
the actual directory. CLI and editor use the same selected local source.

**REQ-modfile-emission** (behavior): Tooling that writes a module file
MUST emit it canonically: UTF-8, LF line endings, two-space indentation,
`module` first, then `deps` and `replace` where present, each sorted by key in
raw-byte order, with directory values retaining their declared spelling; each scalar
spelled as `check-rules.md` REQ-lint-emission spells a scalar, and
never a rendering the file's reader rejects or reads as a different
file.

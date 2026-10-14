# Plan: feature-full

Spec: docs/specs/migrate.md (the tables and the mapped/unmapped
facts), docs/specs/generation.md, docs/specs/plugin-execution.md,
docs/specs/check-rules.md, docs/specs/module-lockfile.md,
docs/specs/dep-verbs.md, docs/specs/build.md; new documents for the
formatter and the language server

- [x] 1. The migration corpus: a curated set of buf configurations
      under testdata, each named for the shape it exercises and
      written from scratch under example names (single module with
      the standard categories; multi-module v2 with per-module
      `ignore_only` and `except`; v1 with `buf.work.yaml`; remote
      plugins with and without versions; local plugins as a name and
      as argv; `inputs.paths` beside a second template; `managed`
      with prefix overrides and with `disable`; `include_imports` and
      `clean`; a dependency on a private registry; the `rpc_allow_*`
      options), a golden of `pb migrate`'s report per entry, the
      suite running migrate over all of them; the goldens start as
      the gap list
- [x] 2. `pb plugin build`: the publisher of a plugin image, packaging
      only — per platform an entrypoint file and optionally a base
      image pinned by digest and extra files, one single-layer image
      per platform with the entrypoint set, a manifest list over
      exactly the platforms given, pushed to the reference named, the
      digest reported; compiling and signing the publisher's own
      (its own spec: the image's shape as build writes it, the
      immutability of what it pushes, the report)
- [x] 3. The plugin catalog: a new repository
      greatliontech/pb-plugins publishing
      `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<version>`
      under buf's names from recipes of its own, no Dockerfile and no
      container engine anywhere in its pipeline: a catalog naming
      each plugin's upstream, its recipe kind and the versions
      published, and a tool that plans, builds a platform tree per
      recipe kind, and publishes through `pb plugin build`; the kinds
      being a Go package cross-compiled to every platform, an npm
      package compiled to a standalone executable per platform, an
      upstream release's prebuilt executable per platform it ships,
      and a C++ target built by bazel on a runner of each platform,
      the Linux trees of the last three layered on a base image
      pinned by digest; the platforms each plugin serves stated per
      plugin in the catalog and visible in its list; every image and
      list signed keyless under the publish workflow's identity; a
      scheduled discovery of upstream versions opening a pull request
      for the versions the catalog lacks, a published tag never
      rebuilt; the initial membership what the projects reference
      (protocolbuffers/go, grpc/go, connectrpc/go, bufbuild/es,
      connectrpc/es, grpc/web, protocolbuffers/js,
      protocolbuffers/csharp, grpc/csharp). In pb: migrate's plugin
      table becomes the rename rule plus a committed copy of the
      catalog's names (versions passed through as spelled, a missing
      build surfacing at the first generate; a versionless reference
      the highest tag the registry lists), a test holding the copy to
      the repository's catalog and the images reachable and signed;
      the trust policy's identity rule for the catalog documented
- [x] 4. `local` plugins with argv: `local: [command, args...]` in the
      generation file, the sandbox spawning the command with its
      arguments, migrate mapping buf's list form
- [x] 5. Generation targets: per-entry `files` globs over the
      workspace's module-relative paths (the glob machinery
      `overrides` has), per-entry `include_imports`, and `clean`
      emptying an entry's output directory of what generation wrote;
      migrate mapping `inputs.paths`, `include_imports` and `clean`,
      a second template becoming further entries
- [x] 6. Computed overrides: managed mode's prefix and suffix class
      as declared derivations (`go_package` from a prefix and the
      module-relative directory, and the java, csharp, ruby, php
      analogues), spelled explicitly, never inferred; migrate mapping
      `go_package_prefix` and its kin
- [x] 7. Rulesets decoupled from the build (the parked draft):
      ruleset imports `{path, version, alias}` in the lint file, rule
      names `<alias>:<id>`, a workspace module importable as a
      ruleset from the working tree, rule files with typed functions
      and per-file imports for functions, the lockfile's `rulesets`
      section, the dep verbs acting on ruleset imports, tidy leaving
      rulesets alone; migrate emitting the alias form; a clean break
      from path-qualified names and module-file ruleset declarations
- [x] 8. Rule variants in buf-rules: the predicates the affected rules
      are built from exported as functions, buf's boolean shaping
      options (`rpc_allow_same_request_response`,
      `rpc_allow_google_protobuf_empty_requests`,
      `rpc_allow_google_protobuf_empty_responses`,
      `ignore_unstable_packages`) as distinct rules under their own
      ids and tags, migrate mapping each option to an exclude and an
      enable, the value-bearing options (`service_suffix`,
      `enum_zero_value_suffix`) unmapped facts naming the one-line
      rule a workspace ruleset declares
- [x] 9. The formatter: a canonical protobuf format — buf's fixed
      style, no options — its own spec, `pb format` with `--diff`,
      `--exit-code` and `--write`, over the workspace's own files
- [x] 10. `breaking.base.file: <path>`, a fourth form beside `ref`,
      `version` and `pinned`: the base read as the descriptor set
      `pb build` writes, bytes trusted by being named, never verified
      through the trust policy (the pinned form's role, stated in the
      clause); the alignment engine unchanged below the base's loader
- [x] 11. Migrate closure: every golden of the corpus reports zero
      unmapped facts, and a local run over the real configurations
      reports the same, recorded per repository by name in the
      commit message; a shape the local run finds missing enters the
      corpus first
- [x] 12. The plugin catalog's first cut: every plugin of buf's registry
      under protocolbuffers, grpc, connectrpc, bufbuild,
      grpc-ecosystem and pluginrpc, and community/planetscale-vtprotobuf
      with the other go and node community generators, that the four
      kinds build, each at upstream's latest release under buf's
      spelling — protoc's own generators
      (cpp, java, kotlin, objc, php, pyi, python, ruby) and grpc's
      C++ plugins (cpp, objc, php, python, ruby) by bazel as csharp
      is, the Go and npm ones cross-compiled, protocolbuffers/js from
      its release; pb's catalog copy grows with it; the
      plugin-catalog-growth issue closes but for grpc/java
- [x] 13. Platforms, the portable half: the repository made public at
      this chunk for the macOS and Windows runners (its history
      scanned once more for any private or customer name, the README
      the one word `wip`, no license yet); the suite on macOS and
      Windows runners in continuous integration and cross-compiled
      release binaries with no C toolchain; the file rules witnessed there
      (case folding, the rename of an open file on windows, the user
      directories); ocifs's store and export on both in its own
      matrix; the local scheme's `.exe` resolution on windows
- [x] 14. The sandbox's darwin row: the Seatbelt backend
      (sandbox-exec profile, rlimits, a process group), its probe
      reporting `OS` or `Minimal`, its `Reach`, on the macOS runners;
      the row admitting an entrypoint that executes a sibling of the
      image's tree, as a bundled runtime's launcher does
- [x] 15. The sandbox's windows row: the AppContainer and Job Object
      backend, its probe, its `Reach`, on the windows runners; the
      row admitting a sibling's execution as the darwin row does
- [x] 16. Runner selection per entry: the default choosing `native`
      where the image serves the host and the row meets the floor,
      `docker` for the rest where a daemon is reachable, a layer's
      runner binding every entry, the report naming each entry's
      runner (witnessed on Linux with an image serving another
      platform alone)
- [x] 17. The native runner on darwin and windows over the sandbox's
      row: `local` plugins under no floor, `oci` plugins from the
      image's entry for the host under the policy's lowering to `OS`,
      the row's world the export and the platform's system
      libraries, runner selection per platforms.md; the
      local-scheme-darwin issue closes; what only hardware or a
      Docker Desktop daemon can witness (the docker runner's live
      cases on darwin and windows) tracked to a machine reporting
      back
- [ ] 18. Campaign close-outs: the delta campaigns outstanding since
      the generation work — chunks 5 to 11 — the language server's
      (chunk 21, every package its commits touched: internal/lsp,
      internal/dep, internal/proto/compile, internal/proto/modfiles,
      internal/source/fetch, cmd/pb), the plugin catalog's (chunks 3,
      12, 19, 20, 24, 25, 26 and 27, in greatliontech/pb-plugins: internal/catalog,
      internal/recipe, internal/pipeline, internal/registry,
      internal/github, internal/web, internal/endpoints, cmd/catalog;
      pb's internal/migrate, cmd/pb's migrate verb,
      internal/plugin/oci) and the campaign over the check subsystem
      with `gitdir`, each run on a clean tree as an hours-class
      background run and its records banked and promoted, every open
      mutant dispositioned; the mutation-campaign-freshness-cost and
      check-campaign-evidence-machine-local issues close, and
      mutation-record-ledger-names-old-packages closes with them, the
      re-measurement under the new names the relation it missed,
      gomutant's retarget rewriting identity alone by design
- [x] 19. The release kind reads beyond GitHub releases: Maven Central
      for grpc/java's per-platform executables, grpc's binary host for
      grpc/node (grpc-tools' executable, numbered by grpc-tools, not
      by grpc); community/scalapb-scala from the native executables
      upstream ships (linux and darwin on amd64, the two it ships);
      the go kind building from a repository tag the module proxy
      lacks (community/chrusty-jsonschema's unprefixed tags,
      community/roadrunner-server-php-grpc's nested module); the
      plugin-catalog-growth issue closes
  - [x] 19.1. Triage gate.
  - [x] 19.2. The go kind from a repository tag: the version's tag
        resolved to its commit through the repository, the module
        fetched at that commit, a nested module's path carrying the
        version's major; discovery through the repository's
        releases; the catalog README's kinds table amended;
        community/chrusty-jsonschema and
        community/roadrunner-server-php-grpc enter.
  - [x] 19.3. The release kind's sources: an asset named by a URL
        beside a release's asset name — Maven Central's executables
        with their sha256 verified, grpc's binary host's archives —
        and discovery through Maven's metadata or the npm registry
        as the recipe says; the README's kinds table amended;
        grpc/java and grpc/node enter.
  - [x] 19.4. community/scalapb-scala enters from upstream's native
        executables at v0.11.17; the 0.11 line's later versions
        (v0.11.18 to v0.11.20) ship as the jar alone with no release,
        the 1.0 line's releases carry the executables again and
        enter with the bump once one is stable; the README's ScalaPB
        sentence says so.
  - [x] 19.5. Close-out: pb's catalog names grow by the five
        entrants (grpc/java, grpc/node, community/scalapb-scala,
        community/chrusty-jsonschema,
        community/roadrunner-server-php-grpc), the
        plugin-catalog-growth issue closes, consolidation, the
        campaign (slotted with chunk 18's where not run).
- [x] 20. The rust kind: a crate's executable installed by cargo on a
      runner of the platform itself, as the bazel kind builds — a
      cross toolchain for darwin and windows from one host needs SDKs
      and linkers the catalog does not carry — its versions
      crates.io's; connectrpc/rust
  - [x] 20.1. Triage gate.
  - [x] 20.2. The kind and connectrpc/rust, a recipe's probe
        parameter for a plugin that refuses to run without one; the
        README's kinds table amended.
  - [x] 20.3. The kind's Linux trees static: cargo's musl targets
        on the linux runners, the pipeline adding them beside the
        pinned toolchain, so a Linux entrypoint runs natively on an
        OS sandbox row, static as buf's is.
  - [x] 20.4. Close-out: pb's catalog names grow by connectrpc/rust,
        consolidation, the campaign (slotted with chunk 18's where
        not run).
- [x] 21. The language server: its own spec (the capabilities served,
      how a file outside the workspace is treated, how findings map
      to diagnostics), `pb lsp` over the compile and the lint engine
      — diagnostics, definition, hover, references over the build's
      descriptors — and document formatting through the formatter
  - [x] 21.1. Triage gate.
  - [x] 21.2. The spec (docs/specs/lsp.md): the session, documents
        as overlays, the diagnostics' content and freshness,
        navigation and hover, dependency files, formatting, the
        lifecycle and transport, the invariants.
  - [x] 21.3. `pb lsp` over the binding: the session loaded
        read-only and reloaded as the verbs load theirs, an unpinned
        requirement diagnosed, documents overlaid,
        the compile's errors and the lint's findings published as
        diagnostics with the client's version, a dependency's file
        addressed by the client's capability (served under the
        `pb-module` scheme, or as a file of a read-only copy
        extracted into the dependency source store, `pb clean
        --sources` emptying it), the lifecycle and the transport; the
        server package placed in the layering table; an in-process
        client suite with the parity, supersession and tree-digest
        witnesses and a dependency's address under each client
        capability; the verb documented.
  - [x] 21.4. The binding moved to greatliontech/lsp (its v0.1.2:
        a request whose context was asked for never recycled, a
        request method sent as a notification dropped): the server's
        own transport and dispatch workarounds removed — a malformed
        body answered, an unknown or undecodable notification dropped
        — the chain installed through the binding's option, its error
        observer logged; the pb witnesses of those behaviours kept
        and extended (an invalid-request body, a framing error, a
        request method as a notification).
  - [x] 21.5. Definition, hover and references over the resolved
        build's descriptors, the cursor mapped through the parser's
        tree.
  - [x] 21.6. Formatting into the canonical form through the
        formatter.
  - [x] 21.7. Close-out: consolidation, the spec's statements
        settled, the campaign.
- [ ] 23. The runner suite's kernel surfaces declared to gomutant's
      observation bracket where paths name them, a SandboxRunner.Run
      mutant then classified by its oracle; what the bracket cannot
      name filed against gomutant with the residue chunk 18 measured;
      the runner-oracle-sandbox-bound issue closes
- [x] 24. The swift kind: `swift build` on a runner of the platform,
      the platforms served those the toolchain builds; grpc/swift,
      grpc/swift-protobuf, connectrpc/swift, connectrpc/swift-mocks,
      bufbuild/connect-swift, bufbuild/connect-swift-mocks, apple/swift
  - [x] 24.1. Triage gate.
  - [x] 24.2. The kind and apple/swift: a SwiftPM product built at
        the repository's tag on the platform's runner with the
        toolchain the catalog pins, swiftly installing it on linux
        and darwin, the Linux trees static through swift.org's
        static Linux SDK (its checksum swift.org's own, read by
        `catalog sdk`), resolved to the package's lockfile where it
        commits one; windows not served (no upstream builds there);
        the README's kinds table amended.
  - [x] 24.3. The connect and grpc plugins: connectrpc/swift and
        swift-mocks, bufbuild/connect-swift and connect-swift-mocks
        at buf's last version from the moved repository, grpc/swift
        from the 1.x line, grpc/swift-protobuf from
        grpc-swift-protobuf.
  - [x] 24.4. Close-out: pb's catalog names grow by the seven,
        consolidation, the campaign (slotted with chunk 18's where
        not run).
- [x] 25. The dart kind: `dart compile exe` on a runner of the platform;
      protocolbuffers/dart, connectrpc/dart
  - [x] 25.1. Triage gate.
  - [x] 25.2. The kind and the two plugins: a package's script
        compiled to an executable at the repository's tag on the
        platform's runner with the Dart SDK the catalog pins, the
        runner installing it from Google's archive at the checksum
        published beside it, the Linux trees over the base (the
        runtime links the C library), every platform served; CI's
        live tests on the windows row too; the README's kinds table
        amended.
  - [x] 25.3. Close-out: pb's catalog names grow by the two,
        consolidation, the campaign (slotted with chunk 18's where
        not run).
- [x] 26. The jvm kind (community/scalapb-zio-grpc among its plugins,
      upstream shipping no native executable, only the jar; and
      community/scalapb-scala's v0.11.18 to v0.11.20, the jar alone
      where the releases around them ship the executable — the jar
      serving every version, as buf builds it, so the plugin moves
      to this kind whole and its published versions stand): a
      jlink'd runtime bundled in the image beside the jar, the
      image's entrypoint the argv `/jre/bin/java -jar <jar>` (the
      fork launch mechanism on it, the runtime's spawn helper being
      no file of a windows tree), the
      jar named relative to the working directory, the tree's root,
      since an OS row resolves the program in the tree and hands the
      arguments as spelled, as plugin-publish.md's build takes it,
      no launcher; grpc/kotlin,
      connectrpc/kotlin, bufbuild/connect-kotlin; bufbuild/validate-java,
      a Go generator upstream, by the go kind; the node kind's
      runtime-bundled variant in the same shape, for a package needing
      its files on disk or a native addon (bufbuild/knit-ts,
      community/stephenh-ts-proto)
  - [x] 26.1. Triage gate.
  - [x] 26.2. pb: an entrypoint argv with arguments across the
        runners, witnessed — the native row's checks over argv[0],
        the arguments carried, the docker runner's as the image
        declares — plugin-execution.md's rows read first, amended
        where a row's statement assumes a one-word entrypoint.
  - [x] 26.3. The catalog's jvm kind: a jar from Maven Central at
        its coordinates (group, artifact, classifier and extension,
        the file named by version; ScalaPB's a jar under `unix.sh`),
        verified against the digest Maven publishes beside it (its
        sha256 where it has one, its sha1 for every artifact), the
        runtime linked by jlink from Temurin's jmods for every
        platform on one host whose own jlink is the same pinned
        release's (the JDK the catalog pins, its assets at
        Adoptium's checksums), the tree `jre/` and the jar, the
        entrypoint argv with the jar relative to the root,
        processes forked rather than spawned through the runtime's
        helper, the Linux trees
        over the base (the runtime links the C library), the probe
        running the argv in the tree, versions from Maven's
        metadata; the README's kinds table amended, its Membership
        paragraph losing the launcher and the release kind's ScalaPB
        sentence, the catalog's ScalaPB comment with it;
        community/scalapb-zio-grpc, grpc/kotlin, connectrpc/kotlin,
        bufbuild/connect-kotlin (deprecated upstream, frozen at its
        last), community/scalapb-scala moved to the kind, v0.11.18
        to v0.11.20 entering, its published v0.11.17 standing.
  - [x] 26.4. bufbuild/validate-java by the go kind
        (cmd/protoc-gen-validate-java of the envoyproxy module at
        its tag, deprecated upstream, at v1.3.3; silent, generating
        for the import that carries PGV's options alone).
  - [x] 26.5. The node kind's runtime-bundled variant: node's own
        binary for every platform from nodejs.org at its published
        checksums, the package installed with its dependencies into
        the tree, the entrypoint argv `/node
        app/node_modules/<package>/<script>` with the script
        relative to the root, one host for every platform, the Linux
        trees over the base; bufbuild/knit-ts,
        community/stephenh-ts-proto (five platforms, dprint-node
        shipping no addon for windows/arm64); the README's node row
        amended.
  - [x] 26.6. Close-out: pb's catalog names grow by the seven,
        consolidation, the campaign (slotted with chunk 18's where
        not run).
- [x] 27. The python kind, the jvm kind's shape over a standalone
      interpreter (python-build-standalone's build per platform, the
      package installed per platform by uv under `app/`, the argv
      `/python/bin/python3 -I app/<entrypoint>.py`): bufbuild/py,
      bufbuild/grpc-py, connectrpc/py; connectrpc/python, a Go
      program shipped inside a wheel, by the go kind from the
      repository's tag, frozen; the catalog then holds buf's tiers
      one and two whole
- [x] 28. The docker runner's stream from the store's verified image:
      the daemon handed the image's own layers and configuration (an
      archive it loads, the docker-archive form under the daemon's
      classic image store, the OCI layout under its containerd
      store) instead of a tar of the export's tree, on
      every platform, so the modes and ownership the image declares
      reach the daemon byte for byte and the export tree leaves the
      daemon's path; plugin-execution.md's store byte path and
      platforms.md's windows refusal amended; the
      docker-store-path-windows issue closes, the windows row's
      protocol coverage restored
- [x] 29. A replaced pair's files addressed by the pair whose bytes
      they are: the `pb-module://` address and the source store's
      copy named by the replacement pair where one applies, as Go's
      module cache and gopls have it, the requirement's name kept to
      the module graph (the module file; the unpinned diagnostics
      already name the source pair); `modfiles.Module` carrying both
      pairs, the requirement it stands for and the source whose
      bytes it holds, `Load` filling both from the root's
      replacements, every name of bytes read from the source pair
      and every name of a requirement from the other; a replaced
      module rendered once, `<path>@<version> => <replacement>` as
      dep-verbs.md spells it, in `Module.Label` and `dep.Pair`
      (today two renderings of a pair, the directory form
      workspace.md's), workspace.md REQ-work-replace stating the
      rendering beside the directory form, the export report
      carrying it; lsp.md REQ-lsp-dependency-files amended; a
      witness that changes a pinned replacement and sees the address
      move with the bytes while the requirement's name stays; the
      lsp-replacement-address issue closes
- [x] 30. The identity audit: every name a layer hands out for bytes
      walked under the identity-audit issue's lenses across the
      resolver, the stores, the lockfile and provenance keys, the
      language server's addresses and the plugin references; each
      finding a defect fixed here or an issue slotted; the Go
      parallels note extended with what the walk finds; the
      identity-audit issue closes
- [x] 31. Adopter bootstrap, from the first adoption's report
      (consumer-bootstrap-and-migration-recovery): migrate.md's
      second-run promise made reachable — REQ-migrate-report has a
      second run with replacements finish a migration whose
      ruleset version went undiscovered, REQ-migrate-rules refuses
      the second run because the first run's files exist; the
      repair is the dep verb that owns versions, `pb dep update
      <ruleset path>` admitting a versionless ruleset import and
      resolving it to the highest release as `go get` does a
      versionless requirement, migrate's unmapped-fact line and
      its tidy failure naming that verb, the report's promise
      retargeted to it (dep-verbs.md, migrate.md, check-rules.md
      amended; spec-first at the chunk: whether tidy, not update,
      is the verb, derived there); the README's `wip` replaced by
      an adopter guide — pb's own authentication beside git's
      credential helpers (netrc under `PBNETRC`, SSH routing by
      the `ssh` setting, no credentials in project files), the
      files a partial migration leaves and how each is finished,
      the local-plugin scheme's explicit trust opt-in and
      first-use pinning, one worked migrate/tidy/generate/lint/
      build/verify run with its expected output — and command
      help naming the guide; the consumer-bootstrap issue closes
- [x] 32. The module cache's entry named by its digest
      (module-cache-pair-keyed): `<escaped version>.<digest>.<kind>`
      under `@v/`, two roots' pins of one pair two entries, `info`
      version-addressed, the language server's source store keyed
      the same, clean and the layout recognition reading the new
      names, an old entry cleaned and refetched; REQ-dep-cache-layout
      and REQ-dep-cache-transparent amended; the issue closes
- [x] 33. A scope for what a server holds of an origin
      (server-holds-origin-lock): the direct store's lock and the
      fetch client's memoized repositories, listings and origins held
      for a scope the holder names — a verb's run, a server's
      judgement — and released at its end, module-proxy.md's lock
      clause and lsp.md REQ-lsp-session stating it; a verb opening
      the origin after a server's judgement without waiting, a
      redirect changed between reloads followed; the issue closes
- [x] 34. A local plugin executed as pinned
      (local-binary-executed-as-pinned): the acquirer copying the
      resolved binary into a directory the generation run owns,
      hashing, pinning and running the copy, the directory created
      with the run and removed with it, a crash's residue by the
      next; plugin-execution.md's local scheme stating the run's
      directory beside REQ-plugin-local-pin; a binary replaced
      between the acquisition and the run executing the acquired
      bytes; the issue closes
- [x] 35. Local pinning dropped: a host binary has no identity pb can
      resolve, so none is claimed — REQ-plugin-local-pin retired, the
      lockfile's `local` scheme and `binary` map and the trust policy's
      `local-pin` knob with it, the local acquirer resolution alone,
      the run directory, its lock and sweep and `--plugins`' residue
      clause gone; the parallels row reads parity
- [x] 36. Every pin held on every use: the provenance record held to
      the trust policy of the day wherever the pin is used and to its
      re-verified evidence wherever the archive is read, once per pair
      a client; evidence served with no trusted root a failure, for
      modules and plugin images alike; `pb dep verify` re-verifying
      cached evidence; provenance.md REQ-prov-pin-held, the trusted
      root term and REQ-prov-plugin-identity, plugin-execution.md's
      posture sentence, REQ-lock-no-silent-downgrade and REQ-dep-verify
       amended
- [ ] 37. Source-scoped schema operations: dependency import closure and generation entry selection, with the existing resolution, provider-collision and tidy contracts preserved outside the explicit scope change.
  - [x] 37.1. Triage gate: reconcile source baseline, toolchain and direct verification, existing mutation residue and the Stipulator execution issue.
  - [x] 37.2. Amend compilation, generation and consumer contracts; define scope/closure regression and property oracles before implementation.
  - [x] 37.3. Implement reachable-source compilation and generation entry selection consistently across CLI/editor consumers; retain whole-input tidy validation and existing pre-effect checks.
  - [ ] 37.4. Run focused tests, full direct project checks and independent review; obtain attributable mutation evidence or track any tool-blocked evidence explicitly.
    - [x] 37.4.1. Direct checks and review: focused regressions/properties, full non-runner race suite, native-runner checks, hygiene/vet/build/cross-build and independent review.
    - [x] 37.4.2. Targeted mutation probes: whole-source expansion, stopped import traversal and ignored generation selection are rejected by deciding tests.
    - [ ] 37.4.3. Restore Stipulator compilation/binding consent and canonical verification when its execution issue lands, then complete the source-scope delta campaign at executable close-out without conflating historical campaign residue.
  - [ ] 37.5. Close-out gate: reconcile the scope correction, adjacent findings, enforcement records and outstanding verifier/campaign obligations before marking the slice complete.
- [ ] 38. Review and collapse redundant request-construction inputs where the schema/entry context provides one source of truth.
  - [x] 38.1. Triage gate: reconcile descriptor-input requirements against package boundaries and separate canonical target-policy reconstruction from shared traversal.
  - [x] 38.2. Share compiler-independent descriptor traversal, derive request order from linked roots, remove redundant caller-supplied order and its consistency guard, and preserve existing request semantics with tests, invariant probes and independent production review.
  - [ ] 38.3. Close-out gate: confirm the staged isolated candidate and documentation review; retain request-construction-campaign-evidence and canonical verification debt, with generation-target-policy assigned to chunk 48.
- [ ] 39. Standalone root-local directory replacements declared in pb.yaml, preserving published requirements and authoring ownership.
  - [x] 39.1. Triage gate: trace parser, resolver, tidy, CLI and editor consumers; retain explicit verification-tool deferrals.
  - [x] 39.2. Define root-only authority and declaring-file path anchors; implement local replacement selection and persistence through dependency edits.
  - [x] 39.3. Verify sibling-directory inputs, dependency declaration/source agreement, non-inheritance, own-policy retention and editor source classification with regression/property tests and direct gates.
  - [ ] 39.4. Close-out gate: complete independent review, commit the coherent correction and reconcile outstanding contract/binding/campaign evidence.
    - [x] 39.4.1. Direct verification and independent review of relative/absolute replacement paths, source ownership and namespace collisions.
    - [ ] 39.4.2. Restore canonical contract/binding verification and campaign close-out after the verifier execution deferral lands.
- [ ] 40. Workspace main-module replacement composition with Go-equivalent path anchoring, workfile precedence and conflict handling.
  - [x] 40.1. Triage gate: compare current resolver contracts with Go's composition rules and retain verifier deferrals.
  - [x] 40.2. Compose effective member directory replacements without rewriting their declarations or inheriting dependency directives; let workfile overrides resolve conflicts before source access.
  - [x] 40.3. Verify retention, same/different anchored paths, overrides, membership authority and source/dependency agreement with direct tests and independent review.
  - [ ] 40.4. Close-out gate: commit the coherent correction and reconcile deferred canonical/binding/campaign verification.
- [ ] 41. Create-only bootstrap and translated migration configuration publication; paused until a Billy-free native and memory publication boundary is available.
  - [ ] 41.1. Triage gate: reconcile all three memory-provider faults in billy-memory-exclusive-create and existing-entry preservation with the replacement boundary.
  - [ ] 41.2. Preserve the paused implementation and expected-red tests; resume against the replacement boundary, enforce no-replace creation for init and migration, reconcile partial effects with replacement contracts, and verify raw concurrent creators, invalid parents, directory races and injected failures.
  - [ ] 41.3. Close-out gate: independent review, attributable mutation evidence and contract/binding evidence reconciled with the verifier deferral.
- [ ] 42. Enforce generation output containment through native path and volume interpretation, ancestor substitution and non-following publication beneath explicitly resolved destinations.
  - [ ] 42.1. Triage gate: reconcile native-volume-output-routing, native-platform witnesses and output identity authority.
  - [ ] 42.2. Implement enforced publication and cleanup boundaries, alias-aware output coordination and applicable regression/property witnesses, including cross-volume Windows destinations.
  - [ ] 42.3. Close-out gate: independent review, mutation evidence and platform-qualified claims.
- [x] 46. Complete OCI override extraction cleanup and reconcile direct and targeted verification, retaining campaign and canonical debt while chunk 41 waits for its replacement boundary.
  - [x] 46.1. Triage gate: retain the chunk 41 dirty implementation and expected-red tests; reconcile invalid override extraction ownership against successful lazy image reads.
  - [x] 46.2. Release owned extraction trees on malformed or partially extracted archive failure and subsequent rejection, preserving successful lazy-read lifetime; verify cleanup without Git/Billy dependency repair.
  - [x] 46.3. Close-out gate: applicable direct verification, attributable targeted mutation evidence and independent review; retain campaign attribution/exhaustive-coverage and canonical debt explicitly.
    - [x] 46.3.1. Verify focused OCI race tests and targeted cleanup/lazy-lifetime probes; make cleanup observation use Unix and Windows temporary-directory variables with a real allocation check, and cross-compile the Windows test binary without claiming runtime evidence.
    - [x] 46.3.2. Independently review the cleanup and portable observation assertions against the coordinator's six-platform contract.
    - [x] 46.3.3. Verify the exact isolated OCI candidate with full direct checks and order-independent exact-membership cleanup witnesses; retain the complete derived consumer oracle, reconcile targeted mutation evidence with the attribution and exhaustive-coverage gap in oci-override-campaign-evidence, and retain canonical debt in stipulator-execution-unavailable.
- [ ] 47. Complete the git-dependency-replacement release prerequisite using independently derived git-go capabilities and a conforming Billy-free consumer filesystem boundary.
  - [ ] 47.1. Triage gate: keep automatic and manual publication held; reconcile canonical capability readiness, all mapped dependency issues, the existing pack-receipt memory-bound issue and remaining verification debt before implementation.
  - [ ] 47.2. Decompose ready migration work into coherent capability integrations before execution; cover every production, test/helper and transitive go-git/Billy path, preserving provenance, origin authority, bounded fetch, SSH lifetime, discovery and isolated fixtures without consumer-shaped git-go stubs.
  - [ ] 47.3. Verify complete dependency removal on supported platform/tag and test closures, conforming native/memory publication and all mapped regressions; reconcile chunks 41 and 42 and existing release revision/asset-set defects.
  - [ ] 47.4. Close-out gate: independently review replacement and release-prerequisite evidence, promote lasting enforcement, and remove the publication hold only after the complete prerequisite is satisfied.
- [ ] 48. Canonical generation request preparation: own all gaps in generation-target-policy against the coordinator's generation contract, retaining shared descriptor traversal and distinct starts, targets and context.
  - [x] 48.1. Triage gate: reconcile schema/provider and dependency-resolution context prerequisites, including chunk 47 integrations where required, before request preparation; decompose any missing prerequisites into numbered work before implementation.
  - [ ] 48.2. Implement canonical target selection: deduplicated unions, individually unmatched patterns, nonempty overall targets, explicit descriptor-input targets and complete job-local closure; support boolean and pattern-list import expansion, including standard imports and traversal through unmatched imports.
    - [x] 48.2.1. Prepare canonical descriptor-input requests from explicit binary artifacts and selected named-job intent independently of source sessions and the legacy generation-file schema; validate the pool, explicit target unions and job-local closures, expand imports uniformly, preserve supplied information in isolated requests and return no partial success.
      - [x] 48.2.1.1. Implement the preparation API, binary-input regressions and graph properties; run focused race checks and targeted load-bearing mutation probes.
      - [x] 48.2.1.2. Independently review and fully verify the isolated candidate; reconcile contract/binding and campaign evidence with stipulator-execution-unavailable and descriptor-preparation-campaign-evidence.
    - [ ] 48.2.2. Integrate contextual schema preparation through that boundary: retain input starts separately from job target selectors and import context; preserve local module/workspace resolution, isolate independent published contexts, implement ordered loose-file lookup and explicit descriptor pooling, and validate contextual provider collisions before deduplication. Preserve explicit standard-path providers with bundled standards only as fallback; descriptor pools must supply their selected closure without ambient source or bundled-descriptor repair. Keep Git/Billy replacement work in chunk 47 and consume its capabilities only where acquisition or filesystem integration requires them.
      - [x] 48.2.2.1. Implement and independently verify captured-byte source preparation: explicit context/provider identities, ordered roots, bound starting occurrences, mixed descriptor bindings and isolated named requests; compile declared closures with complete option-definition metadata, verify regressions/properties and targeted mutants, and reconcile direct verification with source-preparation-campaign-evidence and stipulator-execution-unavailable.
      - [ ] 48.2.2.2. Connect concrete local module/workspace and independent published resolution to captured contexts, retaining acceptance ownership and explicit standard providers; implement locator/glob classification, directory/archive subtree capture, input files selectors and include-root/default-CWD binding, consuming chunk 47 capabilities only where acquisition or filesystem integration requires them.
        - [x] 48.2.2.2.1. Implement and independently review explicit native local-file binding: loose source and descriptor file/glob capture, ordered include roots and CWD defaults, selected root aliases and ordinary-member source selection, deterministic starts, retained bytes and end-to-end named request preparation; obtain focused race and targeted mutation evidence.
        - [ ] 48.2.2.2.2. Integrate local module/workspace directory resolution, module/scope/files selectors, shared workspace provider identities and source-context acceptance through native replacement capabilities; preserve working-tree bytes and subdirectory starting-file semantics.
          - [x] 48.2.2.2.2.1. Bind explicitly prepared local contexts through canonical dependency selection and captured providers into PrepareSources; capture native ordinary-member module trees with an explicit manifest decoder; preserve external canonical roots, standalone/workspace modes, effective replacements, source-author nonactivation and explicit acceptance-authority failures; verify real-filesystem and memory snapshots, properties and targeted mutation kills, then independently review.
          - [x] 48.2.2.2.2.2. Implement native configuration/context discovery and decoding through BindNativeModules into BindLocalModules and Prepare: ancestor discovery, explicit workfile and workspace-disabled mode, external members, module/scope/files selection, canonical aliases and same-selected-context reuse; validate the existing source-only module and workspace fields, preserving strict unknown-field rejection and unrelated authoring configuration without activation; retain portable replacement volumes until effective selection, and explicit injected source authority without legacy dep.Gen or single-lock session behavior.
          - [ ] 48.2.2.2.2.3. Supply the production source-context acquisition authority: read participating pb.lock records and additional pb.work.lock records, retain independent policy/acceptance ownership, diagnose requested-content conflicts, enforce current trust and dependency acceptance checks, persist verified first use before consumption, and enforce frozen source records independently of generation unlocked/alternate-lock selection; verify native and isolated persistence and failure paths through the replacement filesystem boundary.
          - [ ] 48.2.2.2.2.4. Integrate the prepared boundary with canonical callers and review local module/workspace conformance, complete identity and retained-snapshot reporting, including mixed adapter composition, before completing the local binding slice.
        - [ ] 48.2.2.2.3. Integrate independent published resolution and bounded directory/archive provider acquisition, with exact selected roots, provenance and acceptance ownership; consume chunk 47 capabilities and exercise malicious archive boundaries without ambient repair.
        - [ ] 48.2.2.2.4. Close out source binding with complete locator/record dispatch, stdin descriptors, binding replacement and include scopes, composition across adapter kinds and retained-snapshot reporting; review all remaining obligations before marking 48.2.2.2 complete.
    - [ ] 48.2.3. Wire canonical target and import selection into the real preparation callers with job-attributed errors and the all-selected-jobs validation barrier; exercise omitted versus explicitly empty targets, unmatched individual patterns, repeated same-context selection, conflicting independent providers, mixed descriptor bindings, boolean/list import expansion and traversal through unmatched imports. Extend the property generators across these input distinctions, and obtain focused direct and load-bearing mutation evidence before isolated full verification.
  - [ ] 48.3. Apply declared descriptor transformations across the job's matching closure, standard imports included, preserving original-schema and sibling-request isolation and keeping transformation scope separate from target selection.
  - [ ] 48.4. Close-out gate: source and descriptor-input regression/property witnesses, independent review, attributable mutation and contract evidence; complete source-preparation-campaign-evidence and descriptor-preparation-campaign-evidence, and reconcile and close generation-target-policy after every tracked gap is enforced.

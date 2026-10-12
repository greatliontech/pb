# The go-git pin points at a fork carrying the bounded pack parser

Lands: when git-go (greatliontech/git-go, the git library being
derived independently from its canonical capability contracts) carries the fetch under
module-proxy.md REQ-proxy-direct-fetch — the go-git dependency and
its replace dropped together; the parser change is never proposed
upstream, the fork pinned until then; full production/test/transitive removal
and release acceptance are governed by git-dependency-replacement.md in chunk 47.

go.mod replaces github.com/go-git/go-git/v6 with the fork's main on
github.com/thegrumpylion/go-git, a tracking fork: upstream main plus
the parser change that indexes a pack within a delta base cache
budget (module-proxy.md REQ-proxy-direct-fetch:
every fetch indexed within a memory bounded independently of the
pack's decoded size). Upstream's parser, run without a storage to
build a pack's index while the pack is written to disk, held every
delta stream and every resolved object until the pack was parsed,
and the whole fetch of a large history ended the process. Whichever
shape the fork takes, pb's own tests witness the bound against
whatever the pin resolves to (TestPackIndexBounded,
TestLiveWholeFetchBounded).

Replacement features are [Transport clients](../../../git-go/docs/specs/transport/clients.md)
and [Pack interchange](../../../git-go/docs/specs/object/packs.md). The latter's
one-pass receipt contract does not yet settle a quantitative common memory budget.
Keep [git-go's existing pack receipt memory issue](../../../git-go/docs/issues/pack-receipt-memory-bound.md)
and pb's decoded-size-independent bound intact; replacement must establish that
bound across ordinary, fallback and probe fetches before this pin can be removed.

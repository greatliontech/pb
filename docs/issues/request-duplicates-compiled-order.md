# Request construction accepts redundant compiled-schema facts

Lands: the feature-full plan's chunk 38, the request-construction boundary review.

`genrequest.Build` accepts both linked entry files and their derived topological
descriptor order. Its production caller obtains both from one compile result,
but the interface permits divergence and needs a runtime membership check to
reject an entry missing from the supplied order.

The candidate collapse is to accept one authoritative schema/entry representation
and derive the descriptor ordering at that boundary. Preserve dependency-first
ordering, entry order, complete import context, request-local transformations and
standard descriptor interoperability. Do not simply import the compiler's concrete
result into every descriptor consumer without checking package responsibility and
future descriptor-input support.

This needs its own API/package-boundary review rather than being required by the
source-scope correction, whose caller already supplies coherent values. Review
the affected construction tests before removing the now-unrepresentable error
surface; the current guard remains until the interface makes it unnecessary.

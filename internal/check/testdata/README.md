# The fixture corpus

`buf/{lint,breaking}` mirrors `github.com/greatliontech/buf-rules` (a
thin compatibility adapter importing `github.com/greatliontech/pb-rules`),
and `pb-rules/{lint,breaking}` mirrors `github.com/greatliontech/pb-rules`,
copied verbatim from those standalone repositories at synced releases.

buf's lint and breaking catalogs rewritten as pb rule files under
`buf/lint` and `buf/breaking`, tagged with buf's categories and
parameterized via `celEnv: 1` typed rule `params` (`suffix` on
`ENUM_ZERO_VALUE_SUFFIX` and `SERVICE_SUFFIX`, `allow_empty` on
`RPC_REQUEST_STANDARD_NAME` and `RPC_RESPONSE_STANDARD_NAME`,
`allow_same` / `allow_empty_requests` / `allow_empty_responses` on
`RPC_REQUEST_RESPONSE_UNIQUE`, and `ignore_unstable_packages` across
every breaking rule), alongside two schemas built to trip every rule:
`lint/` for the lint rules and `breaking/{old,new}` for the breaking
rules. `lint.txt` and `breaking.txt` are the findings the catalog test
holds the runs to under default parameter values, in the verbs' output
form.

Two of buf's rules are not in the corpus: `PROTOVALIDATE`, which judges
constraint expressions in another language, and
`FILE_SAME_PHP_GENERIC_SERVICES`, whose option protobuf removed from
`descriptor.proto`.

`IMPORT_USED` binds the file, so a file with several unused imports
gets one finding. The corpus groups through `unique`, charged by
the size of its list, never through cel-go's `distinct`, charged by
the square.

Three readings the corpus makes explicit. The FILE variants of the
deletion rules (`MESSAGE_NO_DELETE` and its kin) hold an entity to its
file: under pb's pairing by fully qualified name a move within the
package pairs the entity with its new home, so the finding sits at the
new declaration; the PACKAGE variants hold it to the package alone.
`extensions 4 to max` ends at a different number with
`message_set_wire_format` than without, so removing that option
shrinks the range and `EXTENSION_MESSAGE_NO_DELETE` fires beside
`MESSAGE_SAME_MESSAGE_SET_WIRE_FORMAT`. The `RESERVED_*_NO_DELETE` and `EXTENSION_MESSAGE_NO_DELETE` rules check
interval-union coverage (half-open for message/extension ranges,
inclusive for enum ranges), allowing lossless contiguous range splits
while rejecting any uncovered range number or dropped reserved name.

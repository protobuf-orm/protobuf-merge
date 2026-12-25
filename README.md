# protobuf-merge

Semantically merge two `.proto` files.

Unlike a textual concatenation, `protobuf-merge` understands protobuf structure:
given a **base** and an **overlay**, it overlays the overlay's declarations onto
the base — appending new fields/RPCs/messages and overriding matching ones —
then re-emits clean, `buf`-formatted source.

```shell
protobuf-merge base.proto overlay.proto > merged.proto
```

## Semantics

The **base** (first argument) provides the file header (`edition`/`syntax`,
`package`) and the ordering skeleton. The **overlay** (second argument) is laid
on top:

| Construct                   | Match key         | Behavior                                                                       |
| --------------------------- | ----------------- | ------------------------------------------------------------------------------ |
| message / enum / service    | name              | same-named are merged; overlay-only are appended                               |
| field (incl. `map`)         | number, then name | base order kept; new fields appended; on a match the **overlay wins** in place |
| rpc                         | name              | new RPCs appended; a same-named rpc is **overwritten** (see below)             |
| oneof                       | name              | overlay's new entries appended into the matching `oneof`                       |
| enum value                  | name              | new values appended; on a match the overlay wins                               |
| nested message / enum       | name              | merged recursively                                                             |
| reserved / extension ranges | —                 | base's are preserved                                                           |
| imports                     | path              | unioned; a path both import is one import, `public` if either says so          |
| file options                | name              | unioned; the overlay wins, with every value where it repeats the option        |
| top-level `extend`          | whole block       | overlay's appended, except one identical to a block of the base                |
| option on a message, enum, oneof or service | name | overlay-only are appended; one both declare is **merged** when both values are message literals (see below), and otherwise keeps the base's |
| comments                    | —                 | leading and trailing comments are preserved                                    |

The overlay may be an **incomplete fragment**: it need not declare a header and
may reference types it doesn't define.

### Collisions are refused

Every combination above has one meaning except two elements that claim the same
thing: two fields of one name or one number in a message (a `oneof`'s members
are its message's fields), or two enum values of one number without
`allow_alias`. A compiler refuses such a file and neither claimant is plainly
the one meant, so the merge fails, with or without `-strict`, and names the
message and both claimants:

```
merge: 1 name(s) or number(s) taken twice:
  - M: field number 2 is taken by both "a" (overlay.proto:4:3) and "b" (base.proto:7:3); give one of them another number
```

It is how an overlay that renumbers a field onto another's number, or gives a
value a new name at a number the enum has, is told.

### The `_` placeholder — keep part of the base

When overriding, use `_` where you want to **inherit the base** and only change
the rest:

- **rpc** — `rpc Get(_) returns (GetResponseV2);` keeps the base request type and
  changes only the response (and vice-versa). This lets you tweak one side of an
  existing rpc without restating the other. A base `stream` is kept with the type;
  `(stream _)` adds one to a side that has none.
- **field** — `int64 _ = 2;` keeps the base field's *name* for tag 2 and changes
  only its type/options. (The field is matched to the base by number.)

`_`-based overrides are intentional, so `-strict` does not flag them.

### Options both declare

An option the base and the overlay both put on a message, enum, oneof or
service is merged rather than one of them dropped, when both values are message
literals — which is how an overlay adds an index to `(orm.message)`:

- a field only one side sets is kept as written;
- a list (written `[...]`, or repeated) has the overlay's entries appended, and
  an entry the base already holds is kept once;
- a nested message literal is merged the same way;
- a scalar both set differently keeps the **base's** value and is reported as a
  conflict, so `-strict` fails rather than losing it.

An option whose value is not a message literal (`option deprecated = true;`)
keeps the base's value, and a differing one is likewise reported.

### Output ordering

Services are emitted first, then messages/enums in dependency order:

1. For each rpc, its **request and response are emitted consecutively** (unless
   one was already emitted), each immediately followed by the messages its
   fields reference, transitively.
2. Then any remaining **base** messages/enums in source order — and whenever a
   message's field references a not-yet-emitted message, that message is emitted
   right after it.
3. Then any remaining **overlay-only** messages/enums, likewise.

## Flags

| Flag        | Meaning                                                                                                      |
| ----------- | ------------------------------------------------------------------------------------------------------------ |
| `-o <path>` | write output to a file (default: stdout)                                                                     |
| `-strict`   | fail, with a `file:line` for each, where the overlay redefines a base element or is partly left out (see below) |
| `-compact`  | use the formatter's dynamic layout (short bodies inline) instead of the default `buf`-style layout           |

### What `-strict` reports

| Kind                                                | Reported when                                                                                                                                                                                  |
| --------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `field-renamed`, `field-renumbered`, `field-retyped` | the overlay gives a field, map fields included, another name, number or type                                                                                                                  |
| `rpc-signature`                                     | the overlay gives an rpc another request, response or `stream`                                                                                                                                 |
| `option-value`                                      | both set an option to different values: on the file (the overlay's is used), or on a message, enum, oneof or service (the base's is)                                                           |
| `edition`                                           | the two declare different editions or syntaxes                                                                                                                                                 |
| `declaration-kind`                                  | a top-level message is an enum in the overlay, or the reverse; the overlay's is left out                                                                                                       |
| `dropped`                                           | the overlay puts a `reserved`, `extensions`, group or nested `extend` in something the base declares too, and it is left out; one that says no more than the base already does is not reported |

Names, types and values are compared by what they say, not how they are spelled:
`Foo` and `.pkg.Foo`, or `"x"` and `'x'`, are no difference. The inputs are not
linked, so two spellings of an imported type that may be one are taken to be.

An explicit `_` override is allowed. So are the differences the merge settles as
described above and that are none of these: an enum value's number, a field's
label and options, an rpc's options, and `package`. Without `-strict` none of
the table is an error, and the output is the same either way.

## How it works

1. Parse both files with [`protocompile`](https://github.com/bufbuild/protocompile)'s
   full-fidelity AST (comments and positions preserved).
2. Use the AST as a semantic index and reconstruct a merged source string (base
   skeleton + overlay), carrying each retained/added node's verbatim text and
   comments.
3. Re-parse and pretty-print the result with protocompile's printer — the same
   engine `buf format` uses — so the output is clean regardless of how rough the
   inputs or the intermediate assembly are.

## Testing

Each scenario lives in `testdata/<case>/` as three files you can read:
`a.proto` (base), `b.proto` (overlay), and `want.proto` (expected merged
output), or `want.err` where the merge is refused (the expected error; create it
empty for a new case). A case `-strict` fails has what it says in `want.strict`.
`go test ./...` merges every case and checks it against its `want.proto` (and
that the result parses and is idempotent) or `want.err`, and `-strict` against
`want.strict`, or against saying nothing where there is none. After an intentional behavior change, regenerate the goldens and review the
diff:

```shell
go test ./internal/merge -update
```

## Limitations

- Top-level declaration order follows the ordering rules above, not either
  input's literal order.
- `extend` blocks and extension ranges are passed through from the base but not
  deep-merged: two `extend` blocks that share only some of their fields are both
  kept, and declare those twice. A base-only `reserved` is kept but overlay
  `reserved` is not unioned. The same goes for an overlay's groups and nested
  `extend` blocks in a message the base declares. `-strict` reports each.
- Field matching is scoped: an overlay top-level field is matched against base
  top-level fields, and overlay `oneof` entries against the matching base
  `oneof`. An overlay field that targets a base field living inside a `oneof`
  (or vice-versa) is not cross-matched: it would be declared twice, and is
  refused as a collision.
- Options are de-duplicated by name: a **file** option takes the overlay's value
  on a collision (overlay wins; of a repeated option, all the overlay's values and
  none of the base's); an option on a message/enum/oneof/service is
  merged as described above, keeping the **base's** value where the two set a
  scalar differently. Text alone cannot tell a repeated field from a singular
  one, so a repeated field written as a single `name: {...}` on each side is
  merged as if it were singular; write it as a list to have the overlay's
  entries appended. Comments the overlay puts on a field the base already sets
  are not carried over. The trailing comment on an element's own closing `}`
  line is not carried over.
- A header statement both files have is written once, with the comments of the
  side it is taken from: the base's edition or syntax line, `package` and
  imports, and the overlay's file options.
- Inputs must be valid for the resulting edition. Overlaying constructs that are
  invalid under the base's edition (e.g. proto2 `required` onto an `edition`
  file, or string `reserved` names under editions) is reported as a format
  error on the merged text, not silently corrected.

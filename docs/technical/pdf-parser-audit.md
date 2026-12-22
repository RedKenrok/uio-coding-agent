# PDF parser audit

`internal/mediafile/pdf.go` inspects untrusted PDF attachments and command output to find document boundaries, check `/Encrypt` and read the page count. Because providers require the page count and reject encrypted files, a header-only check is not enough; parsing the cross-reference chain, object streams and page tree stays necessary, while every loop, recursion and allocation must remain strictly bounded and refuse malformed inputs instead of guessing.

## Bounds

- **Stream length arithmetic:** `readIndirectObject` checks `length <= len(parser.data)-streamStart`. Adding the length to the start instead could overflow a signed integer on a huge declared `/Length` (such as `9223372036854775807`) and panic on a slice bound.
- **Cross-reference offsets and counts:** `parseXRefTable` and `parseXRefStream` check `count > maxXRefEntries-len(doc.xref)` (preventing integer overflow bypasses), bound object numbers at `maxObjectNumber` (10,000,000), reject negative offsets and unknown entry flags, and reject 8-byte xref stream integers whose high bit would overflow a signed `int`. `loadCompressedObject` validates `entry.offset` bounds before indexing `doc.data`.
- **Cross-reference chains and encryption:** `loadXRefChain` refuses cyclic `/Prev` chains, refuses chains longer than `maxXRefChain` (64), checks `/Encrypt` on every trailer in the chain, and refuses broken or cyclic `/XRefStm` streams.
- **Decompression and predictor limits:** `decodeStream` inflates at most `maxInflatedBytes` (16 MiB) across the document. `unfilterPNG` caps `columns` at `maxPNGColumns` (1 MiB) and checks `rows > maxInflatedBytes/columns` before allocating output.
- **Object stream header allocation:** `loadCompressedObject` requires `/N <= firstOffset/3+1` before allocating its offset map so a small stream cannot force a large map allocation, and refuses truncated or out-of-range header entries.
- **Page tree and container limits:** `countPageTree` enforces `maxPageTreeDepth` (64) and `maxPageTreeNodes` (4,096) alongside cycle detection, and refuses non-reference `/Kids` entries. `readDict` and `readArray` bound container length at `maxContainerItems` (50,000) in addition to `maxPDFParseDepth` (64).
- **Linear boundary scanning:** `pdfLength` passes the previous `%%EOF` end as a floor to `findStartXRefSince`, keeping repeated `%%EOF` floods strictly `O(len(data))`.

## Fuzz and regression testing

`internal/mediafile/pdf_fuzz_test.go` holds deterministic regression tests (`TestHostilePDFsRefusedSafely`) for deep page trees, cyclic page trees, zlib compression bombs, huge `/Length` values, huge xref counts, cyclic `/Prev` pointers, `/ObjStm` map amplification, 8-byte high-bit xref offsets and repeated `%%EOF` floods, plus two Go fuzz targets (`FuzzPDFInspect` and `FuzzPDFFind`) seeded with valid, compressed `/ObjStm` + `/XRef`, incremental, encrypted, damaged and hostile inputs.

Ten-minute runs of each target on macOS arm64 (Apple M1, 8 workers) made 9 million (`FuzzPDFInspect`) and 15.8 million (`FuzzPDFFind`) executions without a crash or a hang. Repeat them after a change to the parser with `go test -run '^$' -fuzz FuzzPDFInspect -fuzztime 10m ./internal/mediafile`.

[Technical documentation](README.md)

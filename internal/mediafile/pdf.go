package mediafile

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// The limits of one PDF. Claude reads at most 100 pages per request when its context window is under one million tokens, and 100 pages cost about 250,000 tokens, more than most context windows can hold with a conversation. The byte limit leaves room for several documents within OpenAI's 50 MB per request.
const (
	MaxPages         = 100
	MaxDocumentBytes = 20 << 20
)

// Bounds on PDF structure parsing and stream decompression to prevent pathological files from exhausting memory or CPU.
const (
	maxInflatedBytes  = 16 << 20
	maxXRefChain      = 64
	maxXRefEntries    = 200_000
	maxPageTreeNodes  = 4_096
	maxPageTreeDepth  = 64
	maxPDFParseDepth  = 64
	maxContainerItems = 50_000
	maxPNGColumns     = 1 << 20
	maxObjectNumber   = 10_000_000
	startXRefTailScan = 1024
)

// pdfSignature starts every PDF file.
var pdfSignature = []byte("%PDF-")

// pdfEnd ends every PDF file and every revision that an incremental save appended to it.
var pdfEnd = []byte("%%EOF")

// pdfLength returns where the PDF at the start of data ends. It walks %%EOF markers so a literal "%PDF-" inside document metadata or content never truncates the file, while a second PDF concatenated immediately after %%EOF still splits cleanly.
func pdfLength(data []byte) (int, error) {
	if !bytes.HasPrefix(data, pdfSignature) {
		return 0, ErrNotWhole
	}
	lastValidEnd := -1
	searchOffset := len(pdfSignature)
	previousEOFEnd := 0
	for searchOffset < len(data) {
		found := bytes.Index(data[searchOffset:], pdfEnd)
		if found < 0 {
			break
		}
		eofStart := searchOffset + found
		endPosition := eofStart + len(pdfEnd)
		switch {
		case bytes.HasPrefix(data[endPosition:], []byte("\r\n")):
			endPosition += 2
		case bytes.HasPrefix(data[endPosition:], []byte("\n")), bytes.HasPrefix(data[endPosition:], []byte("\r")):
			endPosition++
		}
		// Bound each backward startxref scan at the previous %%EOF so repeated %%EOF bytes stay O(len(data)).
		if _, ok := findStartXRefSince(data[:eofStart], previousEOFEnd); ok {
			lastValidEnd = endPosition
			// If another PDF starts right after %%EOF, or the following bytes cannot begin an incremental PDF revision (object definition or xref), this %%EOF ends the document.
			remainder := bytes.TrimLeft(data[endPosition:], " \t\r\n")
			if len(remainder) == 0 || bytes.HasPrefix(remainder, pdfSignature) || !looksLikeIncrementalUpdate(remainder) {
				return endPosition, nil
			}
		}
		previousEOFEnd = endPosition
		searchOffset = endPosition
	}
	if lastValidEnd < 0 {
		return 0, ErrNotWhole
	}
	return lastValidEnd, nil
}

// firstDocument reads the PDF at the start of data, with its page count and hash.
func firstDocument(data []byte) (core.Media, error) {
	length, err := pdfLength(data)
	if err != nil {
		return core.Media{}, err
	}
	// The capacity is cut too, so an append to one document can never overwrite the next file.
	data = data[:length:length]
	pages, err := pdfPages(data)
	if err != nil {
		return core.Media{}, err
	}
	digest := sha256.Sum256(data)
	return core.Media{Hash: hex.EncodeToString(digest[:]), MediaType: core.PDF, Pages: pages, Bytes: length, Data: data}, nil
}

// ErrEncrypted reports a PDF protected by a password or encryption, which both providers refuse.
var ErrEncrypted = errors.New("an encrypted PDF; providers cannot read it. Remove the password first, for example with: qpdf --decrypt FILE plain.pdf")

// pdfRef represents an indirect PDF object reference (e.g. "3 0 R").
type pdfRef struct {
	number int
}

// pdfName represents a PDF name object (without the leading '/').
type pdfName string

// pdfDict represents a parsed PDF dictionary.
type pdfDict map[string]any

// pdfStream represents a parsed PDF stream dictionary and its raw encoded bytes.
type pdfStream struct {
	dict pdfDict
	data []byte
}

// xrefKind distinguishes uncompressed top-level objects from objects stored inside an /ObjStm stream.
type xrefKind int

const (
	xrefDirect xrefKind = iota + 1
	xrefCompressed
)

// xrefEntry records where one PDF indirect object is located.
type xrefEntry struct {
	kind   xrefKind
	offset int
	objStm int
	index  int
}

// pdfDocument holds the parsed cross-reference table and caches for one PDF file.
type pdfDocument struct {
	data         []byte
	xref         map[int]xrefEntry
	inflated     int
	objectStream map[int]*parsedObjStm
}

// parsedObjStm caches the decompressed contents and object index of one /ObjStm stream.
type parsedObjStm struct {
	data    []byte
	offsets map[int]int
}

// pdfPages parses the trailer, cross-reference table or stream, document catalogue, and page tree of data to return the document's exact page count.
func pdfPages(data []byte) (int, error) {
	eofIndex := bytes.LastIndex(data, pdfEnd)
	if eofIndex < 0 {
		return 0, ErrNotWhole
	}
	xrefOffset, ok := findStartXRef(data[:eofIndex])
	if !ok {
		return 0, errors.New("a PDF whose cross-reference offset cannot be read")
	}
	doc := &pdfDocument{
		data:         data,
		xref:         map[int]xrefEntry{},
		objectStream: map[int]*parsedObjStm{},
	}
	rootRef, encrypted, err := doc.loadXRefChain(xrefOffset)
	if err != nil {
		return 0, err
	}
	if encrypted {
		return 0, ErrEncrypted
	}
	if rootRef.number <= 0 {
		return 0, errors.New("a PDF without a document catalogue")
	}
	catalogueObject, err := doc.loadObject(rootRef.number)
	if err != nil {
		return 0, fmt.Errorf("a PDF whose document catalogue cannot be read: %w", err)
	}
	catalogue, ok := asDict(catalogueObject)
	if !ok {
		return 0, errors.New("a PDF whose document catalogue is not a dictionary")
	}
	pagesRef, ok := catalogue["Pages"].(pdfRef)
	if !ok {
		return 0, errors.New("a PDF without a page tree")
	}
	pagesObject, err := doc.loadObject(pagesRef.number)
	if err != nil {
		return 0, fmt.Errorf("a PDF whose page tree cannot be read: %w", err)
	}
	pagesDict, ok := asDict(pagesObject)
	if !ok {
		return 0, errors.New("a PDF whose page tree root is not a dictionary")
	}
	if count, ok := asInt(pagesDict["Count"]); ok && count > 0 {
		return count, nil
	}
	visited := map[int]bool{}
	count, err := doc.countPageTree(pagesRef.number, 0, visited)
	if err != nil || count <= 0 {
		return 0, errors.New("a PDF whose page count cannot be read")
	}
	return count, nil
}

// looksLikeIncrementalUpdate reports whether remainder begins with a PDF indirect object, xref table, or non-header comment that can start an incremental update revision.
func looksLikeIncrementalUpdate(remainder []byte) bool {
	parser := &pdfParser{data: remainder}
	parser.skipIgnored()
	if parser.position >= len(remainder) {
		return false
	}
	if bytes.HasPrefix(remainder[parser.position:], []byte("xref")) {
		return true
	}
	if _, ok := parser.readInt(); !ok {
		return false
	}
	if _, ok := parser.readInt(); !ok {
		return false
	}
	word, ok := parser.readWord()
	return ok && word == "obj"
}

// findStartXRef locates the startxref keyword immediately before %%EOF and parses its byte offset.
func findStartXRef(prefix []byte) (int, bool) {
	return findStartXRefSince(prefix, 0)
}

// findStartXRefSince locates the startxref keyword within the last startXRefTailScan bytes of prefix without scanning earlier than floorOffset.
func findStartXRefSince(prefix []byte, floorOffset int) (int, bool) {
	windowStart := max(len(prefix)-startXRefTailScan, floorOffset, 0)
	if windowStart >= len(prefix) {
		return 0, false
	}
	window := prefix[windowStart:]
	index := bytes.LastIndex(window, []byte("startxref"))
	if index < 0 {
		return 0, false
	}
	cursor := index + len("startxref")
	for cursor < len(window) && isPDFWhitespace(window[cursor]) {
		cursor++
	}
	digitStart := cursor
	for cursor < len(window) && window[cursor] >= '0' && window[cursor] <= '9' {
		cursor++
	}
	if cursor == digitStart {
		return 0, false
	}
	offset, err := strconv.Atoi(string(window[digitStart:cursor]))
	if err != nil || offset < 0 || offset >= len(prefix) {
		return 0, false
	}
	return offset, true
}

// loadXRefChain walks the cross-reference table or stream at startOffset and follows /Prev pointers for incremental updates, returning the document /Root reference and whether /Encrypt is set.
func (doc *pdfDocument) loadXRefChain(startOffset int) (pdfRef, bool, error) {
	var rootRef pdfRef
	encrypted := false
	visited := map[int]bool{}
	offset := startOffset
	for step := 0; step < maxXRefChain; step++ {
		if offset < 0 || offset >= len(doc.data) {
			return pdfRef{}, false, errors.New("cross-reference offset out of bounds")
		}
		if visited[offset] {
			return pdfRef{}, false, errors.New("cycle in cross-reference chain")
		}
		visited[offset] = true
		parser := &pdfParser{data: doc.data, position: offset}
		parser.skipIgnored()
		var trailer pdfDict
		var err error
		if bytes.HasPrefix(doc.data[parser.position:], []byte("xref")) && (parser.position+4 == len(doc.data) || isPDFDelimiterOrWhitespace(doc.data[parser.position+4])) {
			trailer, err = doc.parseXRefTable(parser)
		} else {
			trailer, err = doc.parseXRefStream(parser)
		}
		if err != nil {
			return pdfRef{}, false, err
		}
		if _, hasEncrypt := trailer["Encrypt"]; hasEncrypt {
			encrypted = true
		}
		if rootRef.number == 0 {
			if ref, ok := trailer["Root"].(pdfRef); ok {
				rootRef = ref
			}
		}
		// Hybrid-reference PDFs point to an additional XRef stream via /XRefStm.
		if rawXRefStm, hasXRefStm := trailer["XRefStm"]; hasXRefStm {
			xrefStmOffset, ok := asInt(rawXRefStm)
			if !ok || xrefStmOffset < 0 || xrefStmOffset >= len(doc.data) {
				return pdfRef{}, false, errors.New("invalid /XRefStm offset")
			}
			if visited[xrefStmOffset] {
				return pdfRef{}, false, errors.New("cycle in /XRefStm reference")
			}
			visited[xrefStmOffset] = true
			streamParser := &pdfParser{data: doc.data, position: xrefStmOffset}
			streamParser.skipIgnored()
			if _, stmErr := doc.parseXRefStream(streamParser); stmErr != nil {
				return pdfRef{}, false, stmErr
			}
		}
		prev, hasPrev := asInt(trailer["Prev"])
		if !hasPrev {
			return rootRef, encrypted, nil
		}
		offset = prev
	}
	return pdfRef{}, false, errors.New("cross-reference chain exceeds limit")
}

// parseXRefTable reads a classic PDF cross-reference table and its following trailer dictionary.
func (doc *pdfDocument) parseXRefTable(parser *pdfParser) (pdfDict, error) {
	parser.position += len("xref")
	for {
		parser.skipIgnored()
		if bytes.HasPrefix(parser.data[parser.position:], []byte("trailer")) {
			parser.position += len("trailer")
			break
		}
		firstObj, ok := parser.readInt()
		if !ok || firstObj < 0 || firstObj > maxObjectNumber {
			return nil, errors.New("invalid xref subsection header")
		}
		count, ok := parser.readInt()
		if !ok || count < 0 || count > maxXRefEntries-len(doc.xref) {
			return nil, errors.New("invalid xref subsection count")
		}
		for index := range count {
			entryOffset, ok := parser.readInt()
			if !ok || entryOffset < 0 {
				return nil, errors.New("invalid xref entry offset")
			}
			if _, ok := parser.readInt(); !ok {
				return nil, errors.New("invalid xref entry generation")
			}
			flag, ok := parser.readWord()
			if !ok || (flag != "n" && flag != "f") {
				return nil, errors.New("invalid xref entry flag")
			}
			if flag == "n" {
				objectNumber := firstObj + index
				if _, exists := doc.xref[objectNumber]; !exists {
					doc.xref[objectNumber] = xrefEntry{kind: xrefDirect, offset: entryOffset}
				}
			}
		}
	}
	value, err := parser.readValue(0)
	if err != nil {
		return nil, err
	}
	trailer, ok := asDict(value)
	if !ok {
		return nil, errors.New("trailer is not a dictionary")
	}
	return trailer, nil
}

// parseXRefStream reads a PDF 1.5+ cross-reference stream object and populates doc.xref.
func (doc *pdfDocument) parseXRefStream(parser *pdfParser) (pdfDict, error) {
	_, _, value, err := parser.readIndirectObject()
	if err != nil {
		return nil, err
	}
	stream, ok := value.(pdfStream)
	if !ok {
		return nil, errors.New("xref object is not a stream")
	}
	if name, _ := stream.dict["Type"].(pdfName); name != "XRef" {
		return nil, errors.New("xref stream missing /Type /XRef")
	}
	decoded, err := doc.decodeStream(stream)
	if err != nil {
		return nil, err
	}
	wArray, ok := stream.dict["W"].([]any)
	if !ok || len(wArray) != 3 {
		return nil, errors.New("xref stream missing valid /W array")
	}
	var widths [3]int
	for i := range 3 {
		width, ok := asInt(wArray[i])
		if !ok || width < 0 || width > 8 {
			return nil, errors.New("invalid /W field width in xref stream")
		}
		widths[i] = width
	}
	rowSize := widths[0] + widths[1] + widths[2]
	if rowSize <= 0 {
		return nil, errors.New("empty /W row size in xref stream")
	}
	size, ok := asInt(stream.dict["Size"])
	if !ok || size < 0 {
		return nil, errors.New("xref stream missing /Size")
	}
	var sections [][2]int
	if indexArray, ok := stream.dict["Index"].([]any); ok && len(indexArray) >= 2 && len(indexArray)%2 == 0 {
		for i := 0; i < len(indexArray); i += 2 {
			first, ok1 := asInt(indexArray[i])
			count, ok2 := asInt(indexArray[i+1])
			if !ok1 || !ok2 || first < 0 || first > maxObjectNumber || count < 0 {
				return nil, errors.New("invalid /Index in xref stream")
			}
			sections = append(sections, [2]int{first, count})
		}
	} else {
		sections = [][2]int{{0, size}}
	}
	cursor := 0
	for _, section := range sections {
		firstObj, count := section[0], section[1]
		if count > maxXRefEntries-len(doc.xref) {
			return nil, errors.New("xref stream exceeds maximum entry limit")
		}
		for index := range count {
			if cursor+rowSize > len(decoded) {
				return nil, errors.New("truncated xref stream")
			}
			entryType := 1
			if widths[0] > 0 {
				var okType bool
				entryType, okType = readBigEndianInt(decoded[cursor : cursor+widths[0]])
				if !okType {
					return nil, errors.New("xref stream entry type overflow")
				}
			}
			field2, okField2 := readBigEndianInt(decoded[cursor+widths[0] : cursor+widths[0]+widths[1]])
			field3, okField3 := readBigEndianInt(decoded[cursor+widths[0]+widths[1] : cursor+rowSize])
			if !okField2 || !okField3 {
				return nil, errors.New("xref stream field overflow")
			}
			cursor += rowSize
			objectNumber := firstObj + index
			if _, exists := doc.xref[objectNumber]; exists {
				continue
			}
			switch entryType {
			case 0:
			case 1:
				doc.xref[objectNumber] = xrefEntry{kind: xrefDirect, offset: field2}
			case 2:
				doc.xref[objectNumber] = xrefEntry{kind: xrefCompressed, objStm: field2, index: field3}
			default:
				return nil, errors.New("invalid xref stream entry type")
			}
		}
	}
	return stream.dict, nil
}

// loadObject loads and parses the indirect object identified by number.
func (doc *pdfDocument) loadObject(number int) (any, error) {
	entry, ok := doc.xref[number]
	if !ok {
		return nil, fmt.Errorf("object %d not found in xref", number)
	}
	if entry.kind == xrefDirect {
		if entry.offset < 0 || entry.offset >= len(doc.data) {
			return nil, fmt.Errorf("object %d offset out of bounds", number)
		}
		parser := &pdfParser{data: doc.data, position: entry.offset}
		_, _, value, err := parser.readIndirectObject()
		return value, err
	}
	return doc.loadCompressedObject(entry.objStm, number)
}

// loadCompressedObject reads an object stored inside an /ObjStm stream, caching the decompressed stream.
func (doc *pdfDocument) loadCompressedObject(streamObjectNumber, targetObjectNumber int) (any, error) {
	cached, ok := doc.objectStream[streamObjectNumber]
	if !ok {
		entry, exists := doc.xref[streamObjectNumber]
		if !exists || entry.kind != xrefDirect {
			return nil, fmt.Errorf("object stream %d not found", streamObjectNumber)
		}
		if entry.offset < 0 || entry.offset >= len(doc.data) {
			return nil, fmt.Errorf("object stream %d offset out of bounds", streamObjectNumber)
		}
		parser := &pdfParser{data: doc.data, position: entry.offset}
		_, _, rawObject, err := parser.readIndirectObject()
		if err != nil {
			return nil, err
		}
		stream, ok := rawObject.(pdfStream)
		if !ok {
			return nil, fmt.Errorf("object %d is not a stream", streamObjectNumber)
		}
		decoded, err := doc.decodeStream(stream)
		if err != nil {
			return nil, err
		}
		count, ok := asInt(stream.dict["N"])
		if !ok || count < 0 || count > maxXRefEntries {
			return nil, errors.New("invalid /N in object stream")
		}
		firstOffset, ok := asInt(stream.dict["First"])
		if !ok || firstOffset < 0 || firstOffset > len(decoded) {
			return nil, errors.New("invalid /First in object stream")
		}
		// Each object header entry requires at least two integers and whitespace (at least 3 bytes), preventing a tiny stream from forcing a giant map allocation.
		if count > firstOffset/3+1 {
			return nil, errors.New("object stream /N exceeds header size")
		}
		headerParser := &pdfParser{data: decoded[:firstOffset]}
		offsets := make(map[int]int, count)
		for range count {
			objNum, ok1 := headerParser.readInt()
			relOffset, ok2 := headerParser.readInt()
			if !ok1 || !ok2 || relOffset < 0 || relOffset >= len(decoded)-firstOffset {
				return nil, errors.New("invalid object stream header entry")
			}
			offsets[objNum] = firstOffset + relOffset
		}
		cached = &parsedObjStm{data: decoded, offsets: offsets}
		doc.objectStream[streamObjectNumber] = cached
	}
	offset, exists := cached.offsets[targetObjectNumber]
	if !exists {
		return nil, fmt.Errorf("object %d not found in object stream %d", targetObjectNumber, streamObjectNumber)
	}
	parser := &pdfParser{data: cached.data, position: offset}
	return parser.readValue(0)
}

// decodeStream decodes raw or /FlateDecode stream bytes (including PNG row predictors when /DecodeParms sets /Predictor >= 10) within maxInflatedBytes.
func (doc *pdfDocument) decodeStream(stream pdfStream) ([]byte, error) {
	filter := stream.dict["Filter"]
	data := stream.data
	if filter != nil {
		var filterName pdfName
		switch typed := filter.(type) {
		case pdfName:
			filterName = typed
		case []any:
			if len(typed) == 1 {
				filterName, _ = typed[0].(pdfName)
			}
		}
		if filterName != "FlateDecode" {
			return nil, fmt.Errorf("unsupported PDF stream filter %v", filter)
		}
		remaining := maxInflatedBytes - doc.inflated
		if remaining <= 0 {
			return nil, errors.New("PDF stream decompression limit exceeded")
		}
		reader, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		inflated, readErr := io.ReadAll(io.LimitReader(reader, int64(remaining)+1))
		_ = reader.Close()
		if readErr != nil {
			return nil, readErr
		}
		if len(inflated) > remaining {
			return nil, errors.New("PDF stream decompression limit exceeded")
		}
		doc.inflated += len(inflated)
		data = inflated
	}
	settings := stream.dict["DecodeParms"]
	if list, ok := settings.([]any); ok && len(list) == 1 {
		settings = list[0]
	}
	if parms, ok := asDict(settings); ok {
		if predictor, ok := asInt(parms["Predictor"]); ok && predictor >= 10 {
			columns := 1
			if cols, ok := asInt(parms["Columns"]); ok && cols > 0 {
				columns = cols
			}
			return unfilterPNG(data, columns)
		}
	}
	return data, nil
}

// unfilterPNG reverses PNG row predictors (types 0..4) used by PDF FlateDecode cross-reference streams.
func unfilterPNG(data []byte, columns int) ([]byte, error) {
	if columns <= 0 || columns > maxPNGColumns {
		return nil, errors.New("invalid PNG predictor column count")
	}
	stride := columns + 1
	if len(data)%stride != 0 {
		return nil, errors.New("invalid PNG predictor stream length")
	}
	rows := len(data) / stride
	if rows > maxInflatedBytes/columns {
		return nil, errors.New("PNG predictor output exceeds limit")
	}
	output := make([]byte, rows*columns)
	for row := range rows {
		filterType := data[row*stride]
		src := data[row*stride+1 : (row+1)*stride]
		dst := output[row*columns : (row+1)*columns]
		var prev []byte
		if row > 0 {
			prev = output[(row-1)*columns : row*columns]
		}
		for col := range columns {
			var left, up, upLeft byte
			if col > 0 {
				left = dst[col-1]
			}
			if prev != nil {
				up = prev[col]
				if col > 0 {
					upLeft = prev[col-1]
				}
			}
			switch filterType {
			case 0:
				dst[col] = src[col]
			case 1:
				dst[col] = src[col] + left
			case 2:
				dst[col] = src[col] + up
			case 3:
				dst[col] = src[col] + byte((int(left)+int(up))/2)
			case 4:
				dst[col] = src[col] + paethPredictor(left, up, upLeft)
			default:
				return nil, fmt.Errorf("unsupported PNG predictor filter %d", filterType)
			}
		}
	}
	return output, nil
}

// paethPredictor computes the standard PNG Paeth predictor byte.
func paethPredictor(left, up, upLeft byte) byte {
	estimate := int(left) + int(up) - int(upLeft)
	distLeft := absInt(estimate - int(left))
	distUp := absInt(estimate - int(up))
	distUpLeft := absInt(estimate - int(upLeft))
	if distLeft <= distUp && distLeft <= distUpLeft {
		return left
	}
	if distUp <= distUpLeft {
		return up
	}
	return upLeft
}

// absInt returns the absolute value of value.
func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

// countPageTree walks a PDF /Pages tree with depth limit, cycle detection and a node budget when /Count is absent.
func (doc *pdfDocument) countPageTree(objectNumber, depth int, visited map[int]bool) (int, error) {
	if depth > maxPageTreeDepth {
		return 0, errors.New("page tree depth exceeds limit")
	}
	if visited[objectNumber] {
		return 0, errors.New("cycle in page tree")
	}
	if len(visited) >= maxPageTreeNodes {
		return 0, errors.New("page tree exceeds node limit")
	}
	visited[objectNumber] = true
	object, err := doc.loadObject(objectNumber)
	if err != nil {
		return 0, err
	}
	dict, ok := asDict(object)
	if !ok {
		return 0, errors.New("page tree node is not a dictionary")
	}
	nodeType, _ := dict["Type"].(pdfName)
	if nodeType == "Page" {
		return 1, nil
	}
	kids, ok := dict["Kids"].([]any)
	if !ok {
		return 0, errors.New("page tree node missing /Kids")
	}
	total := 0
	for _, kid := range kids {
		ref, ok := kid.(pdfRef)
		if !ok {
			return 0, errors.New("invalid /Kids entry in page tree")
		}
		subCount, err := doc.countPageTree(ref.number, depth+1, visited)
		if err != nil {
			return 0, err
		}
		total += subCount
	}
	return total, nil
}

// pdfParser is a minimal bounded recursive-descent parser for PDF objects, skipping comments and literal/hex strings so strings containing keywords never confuse structure parsing.
type pdfParser struct {
	data     []byte
	position int
}

// skipIgnored advances past PDF whitespace and % comments.
func (parser *pdfParser) skipIgnored() {
	for parser.position < len(parser.data) {
		ch := parser.data[parser.position]
		if isPDFWhitespace(ch) {
			parser.position++
			continue
		}
		if ch == '%' {
			for parser.position < len(parser.data) && parser.data[parser.position] != '\n' && parser.data[parser.position] != '\r' {
				parser.position++
			}
			continue
		}
		return
	}
}

// readIndirectObject parses "<num> <gen> obj <value> [stream ... endstream] endobj".
func (parser *pdfParser) readIndirectObject() (int, int, any, error) {
	objectNumber, ok := parser.readInt()
	if !ok {
		return 0, 0, nil, errors.New("expected object number")
	}
	generation, ok := parser.readInt()
	if !ok {
		return 0, 0, nil, errors.New("expected generation number")
	}
	keyword, ok := parser.readWord()
	if !ok || keyword != "obj" {
		return 0, 0, nil, errors.New("expected obj keyword")
	}
	value, err := parser.readValue(0)
	if err != nil {
		return 0, 0, nil, err
	}
	parser.skipIgnored()
	if dict, ok := asDict(value); ok && bytes.HasPrefix(parser.data[parser.position:], []byte("stream")) {
		parser.position += len("stream")
		if parser.position < len(parser.data) && parser.data[parser.position] == '\r' {
			parser.position++
		}
		if parser.position < len(parser.data) && parser.data[parser.position] == '\n' {
			parser.position++
		}
		streamStart := parser.position
		var streamData []byte
		if rawLength, hasLength := dict["Length"]; hasLength {
			length, ok := asInt(rawLength)
			if ok && length >= 0 && length <= len(parser.data)-streamStart {
				streamData = parser.data[streamStart : streamStart+length]
				parser.position = streamStart + length
			} else if ok {
				return 0, 0, nil, errors.New("invalid PDF stream /Length")
			}
		}
		if streamData == nil {
			endIdx := bytes.Index(parser.data[streamStart:], []byte("endstream"))
			if endIdx < 0 {
				return 0, 0, nil, errors.New("unterminated PDF stream")
			}
			streamData = bytes.TrimRight(parser.data[streamStart:streamStart+endIdx], "\r\n")
			parser.position = streamStart + endIdx
		}
		return objectNumber, generation, pdfStream{dict: dict, data: streamData}, nil
	}
	return objectNumber, generation, value, nil
}

// readValue parses one PDF object value with recursion depth bounded by maxPDFParseDepth.
func (parser *pdfParser) readValue(depth int) (any, error) {
	if depth > maxPDFParseDepth {
		return nil, errors.New("PDF nesting depth exceeded")
	}
	parser.skipIgnored()
	if parser.position >= len(parser.data) {
		return nil, errors.New("unexpected end of PDF object")
	}
	ch := parser.data[parser.position]
	switch ch {
	case '<':
		if parser.position+1 < len(parser.data) && parser.data[parser.position+1] == '<' {
			return parser.readDict(depth + 1)
		}
		return parser.readHexString()
	case '[':
		return parser.readArray(depth + 1)
	case '(':
		return parser.readLiteralString()
	case '/':
		return parser.readName()
	default:
		saved := parser.position
		word, ok := parser.readWord()
		if !ok {
			return nil, errors.New("unexpected token in PDF")
		}
		if number, err := strconv.Atoi(word); err == nil {
			afterFirst := parser.position
			if _, okGen := parser.readInt(); okGen {
				if refWord, okRef := parser.readWord(); okRef && refWord == "R" {
					return pdfRef{number: number}, nil
				}
			}
			parser.position = afterFirst
			return number, nil
		}
		_ = saved
		return word, nil
	}
}

// readDict parses a PDF dictionary delimited by << and >>.
func (parser *pdfParser) readDict(depth int) (pdfDict, error) {
	parser.position += 2 // skip "<<"
	dict := pdfDict{}
	for {
		parser.skipIgnored()
		if parser.position+1 < len(parser.data) && parser.data[parser.position] == '>' && parser.data[parser.position+1] == '>' {
			parser.position += 2
			return dict, nil
		}
		if len(dict) >= maxContainerItems {
			return nil, errors.New("PDF dictionary exceeds item limit")
		}
		if parser.position >= len(parser.data) || parser.data[parser.position] != '/' {
			return nil, errors.New("expected name key in PDF dictionary")
		}
		keyName, err := parser.readName()
		if err != nil {
			return nil, err
		}
		val, err := parser.readValue(depth)
		if err != nil {
			return nil, err
		}
		dict[string(keyName)] = val
	}
}

// readArray parses a PDF array delimited by [ and ].
func (parser *pdfParser) readArray(depth int) ([]any, error) {
	parser.position++ // skip '['
	var items []any
	for {
		parser.skipIgnored()
		if parser.position >= len(parser.data) {
			return nil, errors.New("unterminated PDF array")
		}
		if parser.data[parser.position] == ']' {
			parser.position++
			return items, nil
		}
		if len(items) >= maxContainerItems {
			return nil, errors.New("PDF array exceeds item limit")
		}
		item, err := parser.readValue(depth)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
}

// readLiteralString skips a PDF literal string (...) handling nested parentheses and backslash escapes.
func (parser *pdfParser) readLiteralString() (string, error) {
	start := parser.position
	parser.position++ // skip '('
	nesting := 1
	for parser.position < len(parser.data) && nesting > 0 {
		ch := parser.data[parser.position]
		parser.position++
		if ch == '\\' && parser.position < len(parser.data) {
			parser.position++
			continue
		}
		switch ch {
		case '(':
			nesting++
		case ')':
			nesting--
		}
	}
	if nesting != 0 {
		return "", errors.New("unterminated PDF literal string")
	}
	return string(parser.data[start:parser.position]), nil
}

// readHexString skips a PDF hexadecimal string <...>.
func (parser *pdfParser) readHexString() (string, error) {
	start := parser.position
	parser.position++ // skip '<'
	for parser.position < len(parser.data) && parser.data[parser.position] != '>' {
		parser.position++
	}
	if parser.position >= len(parser.data) {
		return "", errors.New("unterminated PDF hex string")
	}
	parser.position++ // skip '>'
	return string(parser.data[start:parser.position]), nil
}

// readName parses a PDF /Name token.
func (parser *pdfParser) readName() (pdfName, error) {
	parser.position++ // skip '/'
	start := parser.position
	for parser.position < len(parser.data) && !isPDFDelimiterOrWhitespace(parser.data[parser.position]) {
		parser.position++
	}
	return pdfName(parser.data[start:parser.position]), nil
}

// readWord reads the next non-delimiter token.
func (parser *pdfParser) readWord() (string, bool) {
	parser.skipIgnored()
	start := parser.position
	for parser.position < len(parser.data) && !isPDFDelimiterOrWhitespace(parser.data[parser.position]) {
		parser.position++
	}
	if parser.position == start {
		return "", false
	}
	return string(parser.data[start:parser.position]), true
}

// readInt reads the next integer token.
func (parser *pdfParser) readInt() (int, bool) {
	word, ok := parser.readWord()
	if !ok {
		return 0, false
	}
	value, err := strconv.Atoi(word)
	if err != nil {
		return 0, false
	}
	return value, true
}

// readBigEndianInt decodes a big-endian non-negative integer of up to 8 bytes, refusing values whose high bit would overflow a signed int.
func readBigEndianInt(raw []byte) (int, bool) {
	if len(raw) > 8 {
		return 0, false
	}
	var result uint64
	for _, b := range raw {
		result = (result << 8) | uint64(b)
	}
	if result > uint64(int(^uint(0)>>1)) {
		return 0, false
	}
	return int(result), true
}

// asDict extracts a pdfDict from a parsed value or pdfStream.
func asDict(value any) (pdfDict, bool) {
	switch typed := value.(type) {
	case pdfDict:
		return typed, true
	case pdfStream:
		return typed.dict, true
	default:
		return nil, false
	}
}

// asInt extracts an int from a parsed PDF value.
func asInt(value any) (int, bool) {
	number, ok := value.(int)
	return number, ok
}

// isPDFWhitespace reports whether ch is a PDF whitespace byte.
func isPDFWhitespace(ch byte) bool {
	return ch == 0 || ch == '\t' || ch == '\n' || ch == '\f' || ch == '\r' || ch == ' '
}

// isPDFDelimiterOrWhitespace reports whether ch terminates a PDF regular token.
func isPDFDelimiterOrWhitespace(ch byte) bool {
	if isPDFWhitespace(ch) {
		return true
	}
	switch ch {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

// checkDocument refuses a PDF that a provider would refuse or that would crowd out the conversation, with a remedy that names a command. name is the file or command the document came from.
func checkDocument(document core.Media, name string) error {
	if document.Pages <= MaxPages && document.Bytes <= MaxDocumentBytes {
		return nil
	}
	return fmt.Errorf("%s is a PDF of %s; the limit is %d pages and %d MiB. Send the text alone with: pdftotext %s -", name, document.Describe(), MaxPages, MaxDocumentBytes>>20, shellWord(name))
}

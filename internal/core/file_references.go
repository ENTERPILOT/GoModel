package core

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"strings"
)

// fileReferenceTypes are the "type" values of the objects through which a
// request hands a provider file to a model: OpenAI Responses and chat content
// parts and computer screenshots, and Anthropic file sources and container
// uploads. A file_id anywhere else (a tool argument, an annotation the client
// replays, metadata) is data the provider does not dereference.
var fileReferenceTypes = []string{"input_file", "input_image", "file", "container_upload", "computer_screenshot"}

// FileReferences returns the provider file IDs that a JSON request body asks a
// model to read, in document order: refs are named by a structure only a file
// reference has, mentions by a "fileid://" URI in a string, which may as well
// be prose about such URIs. body may hold several JSON values, as a batch
// input file does. Member names are matched the way the gateway's own
// decoders match them, without regard to letter case, and every occurrence of
// a repeated member counts, so a reference cannot hide from this reader and
// still reach the provider. body is read once, whatever its nesting.
func FileReferences(body []byte) (refs, mentions []string, err error) {
	decoder := jsontext.NewDecoder(bytes.NewReader(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	var stack []fileReferenceFrame
	for {
		token, err := decoder.ReadToken()
		if errors.Is(err, io.EOF) && len(stack) == 0 {
			return refs, mentions, nil
		}
		if err != nil {
			return nil, nil, err
		}
		var parent *fileReferenceFrame
		if len(stack) > 0 {
			parent = &stack[len(stack)-1]
		}
		kind := token.Kind()
		if parent != nil && parent.object && !parent.named && kind == '"' {
			parent.name, parent.named = token.String(), true
			continue
		}
		switch kind {
		case '{', '[':
			frame := fileReferenceFrame{object: kind == '{'}
			if parent != nil {
				frame.key = parent.name
			}
			stack = append(stack, frame)
			continue
		case '}', ']':
			frame := *parent
			stack = stack[:len(stack)-1]
			parent = nil
			if len(stack) > 0 {
				parent = &stack[len(stack)-1]
			}
			refs = append(refs, frame.close(parent)...)
		case '"':
			text := token.String()
			mentions = appendFileMentions(mentions, text)
			if parent != nil {
				parent.value(text)
			}
		}
		if parent != nil {
			parent.named = false
		}
	}
}

// fileReferenceFrame is one open object or array while FileReferences reads.
type fileReferenceFrame struct {
	object bool
	// key is the member name the value sits under, empty in an array.
	key string
	// name is the member whose value is read next; named is false while the
	// object waits for a member name.
	name  string
	named bool
	// references reports a "type" member in fileReferenceTypes.
	references bool
	// ids are the file IDs the value holds: an object's file_id members, or
	// the strings of a "file_ids" array. nested are those of an object's
	// "file" member, and listed those of its "file_ids" member.
	ids, nested, listed []string
}

// value records a string member of an object or a string element of an array.
func (f *fileReferenceFrame) value(text string) {
	switch {
	case !f.object:
		if strings.EqualFold(f.key, "file_ids") {
			f.ids = append(f.ids, text)
		}
	case strings.EqualFold(f.name, "type"):
		f.references = f.references || slices.Contains(fileReferenceTypes, text)
	case strings.EqualFold(f.name, "file_id"):
		f.ids = append(f.ids, text)
	}
}

// close returns the file references the finished value makes and hands the
// IDs its parent decides about up to it.
func (f *fileReferenceFrame) close(parent *fileReferenceFrame) []string {
	if !f.object {
		if parent != nil && parent.object {
			parent.listed = append(parent.listed, f.ids...)
		}
		return nil
	}
	if parent != nil && parent.object && strings.EqualFold(f.key, "file") {
		// Chat nests the file fields under "file"; the part's type decides.
		parent.nested = append(parent.nested, f.ids...)
	}
	var refs []string
	if f.references {
		refs = append(append(refs, f.ids...), f.nested...)
	}
	switch {
	case strings.EqualFold(f.key, "container"), strings.EqualFold(f.key, "environment"):
		// A code interpreter container and a shell environment mount the
		// files they list.
		refs = append(refs, f.listed...)
	case strings.EqualFold(f.key, "input_image_mask") && !f.references:
		refs = append(refs, f.ids...)
	}
	return refs
}

// fileURIScheme marks a file ID written into message text, the way Bailian
// hands an uploaded document to a model: "fileid://file-1,fileid://file-2".
const fileURIScheme = "fileid://"

// appendFileMentions appends the file IDs text names with fileURIScheme, in
// any letter case and with or without space before the ID.
func appendFileMentions(mentions []string, text string) []string {
	for len(text) >= len(fileURIScheme) {
		at := strings.Index(text, fileURIScheme[len(fileURIScheme)-3:])
		if at < 0 {
			return mentions
		}
		named := at >= len(fileURIScheme)-3 && strings.EqualFold(text[at-(len(fileURIScheme)-3):at], fileURIScheme[:len(fileURIScheme)-3])
		text = text[at+3:]
		if !named {
			continue
		}
		id := strings.TrimLeft(text, " \t\r\n/")
		if end := strings.IndexFunc(id, notFileIDRune); end >= 0 {
			id = id[:end]
		}
		if id != "" {
			mentions = append(mentions, id)
		}
	}
	return mentions
}

func notFileIDRune(r rune) bool {
	return r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
}

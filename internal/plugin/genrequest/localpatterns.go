package genrequest

import (
	"strings"
	"unicode/utf8"
)

// directoryPatterns derives the proper directory prefixes of a validated glob.
// Complete matching still belongs to glob. Each separator contributes its prefix;
// terminal globstars also admit deeper prefixes. Only the branch containing a
// prefix is selected; earlier groups remain intact, avoiding a Cartesian expansion
// while preserving star-token boundaries.
func directoryPatterns(text string) (func(string) bool, error) {
	i := 0
	shape := patternSequence(text, &i, false)
	for i := range shape.prefixes {
		shape.prefixes[i] = flattenPattern(shape.prefixes[i])
	}
	for i := range shape.tails {
		shape.tails[i] = flattenPattern(shape.tails[i])
	}
	prefixes, err := compilePatterns(shape.prefixes)
	if err != nil {
		return nil, err
	}
	tails, err := compilePatterns(shape.tails)
	if err != nil {
		return nil, err
	}
	return func(path string) bool {
		return matchesAny(prefixes, path) || matchesAny(tails, path+"/")
	}, nil
}

type patternShape struct {
	text            string
	prefixes, tails []string
	empty           bool
}

// empty means syntactically empty, not wildcard-nullable: an ordinary star
// consuming zero runes still prevents an adjacent ** from becoming a globstar.
func patternSequence(text string, pos *int, grouped bool) patternShape {
	result := patternShape{empty: true}
	for *pos < len(text) && !(grouped && (text[*pos] == ',' || text[*pos] == '}')) {
		begin := *pos
		atom := patternShape{}
		switch text[*pos] {
		case '{':
			*pos++
			for {
				branch := patternSequence(text, pos, true)
				for _, p := range branch.prefixes {
					atom.prefixes = append(atom.prefixes, "\xff"+p+"\xff")
				}
				for _, p := range branch.tails {
					atom.tails = append(atom.tails, "\xff"+p+"\xff")
				}
				atom.empty = atom.empty || branch.empty
				end := text[*pos]
				*pos++
				if end == '}' {
					break
				}
			}
		case '[':
			*pos++
			if text[*pos] == '!' {
				*pos++
			}
			// A leading ] is a class member, not the closing delimiter.
			if text[*pos] == ']' {
				*pos++
			}
			for text[*pos] != ']' {
				if text[*pos] == '\\' {
					*pos++
				}
				_, size := utf8.DecodeRuneInString(text[*pos:])
				*pos += size
			}
			*pos++
		case '*':
			for *pos < len(text) && text[*pos] == '*' {
				*pos++
			}
			if *pos-begin == 2 {
				atom.tails = []string{"**"}
			}
		case '\\':
			*pos++
			if text[*pos] == '/' {
				atom.prefixes = []string{""}
			}
			_, size := utf8.DecodeRuneInString(text[*pos:])
			*pos += size
		default:
			if text[*pos] == '/' {
				atom.prefixes = []string{""}
			}
			_, size := utf8.DecodeRuneInString(text[*pos:])
			*pos += size
		}
		atom.text = text[begin:*pos]
		for _, prefix := range atom.prefixes {
			result.prefixes = append(result.prefixes, result.text+prefix)
		}
		if !atom.empty {
			result.tails = nil
		}
		for _, tail := range atom.tails {
			result.tails = append(result.tails, result.text+tail)
		}
		result.text += atom.text
		result.empty = result.empty && atom.empty
	}
	return result
}

// A selected group branch can be unwrapped except that *{*,x} must not become
// the globstar **. Internal invalid-UTF8 markers (impossible in a validated glob)
// retain the removed group boundaries until adjacent star runs are normalized.
// Three ordinary stars prevent that promotion. Removing group syntax saves more
// bytes than this normalization adds, so derived patterns stay within the input
// language's size bound, without expanding alternative products.
func flattenPattern(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		switch text[i] {
		case 0xff:
			i++
		case '\\':
			start := i
			i++
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
			out.WriteString(text[start:i])
		case '*':
			stars, boundary, between := 0, false, false
			for i < len(text) && (text[i] == '*' || text[i] == 0xff) {
				if text[i] == 0xff {
					boundary = true
				} else {
					between = between || stars > 0 && boundary
					stars++
				}
				i++
			}
			if stars == 2 && between {
				stars = 3
			}
			out.WriteString(strings.Repeat("*", stars))
		default:
			out.WriteByte(text[i])
			i++
		}
	}
	return out.String()
}

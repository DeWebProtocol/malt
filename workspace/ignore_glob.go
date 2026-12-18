package workspace

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"
)

type ignoreRule struct {
	IgnoreMatch
	match   *regexp.Regexp
	dirOnly bool
}

// Translate a single glob to an anchored regexp. Only the matching layer
// uses regular expressions. Rule order, parent exclusions and scope belong
// to the policy layer.
func compileIgnore(raw string, tier ignoreTier, escape rune) (ignoreRule, bool, error) {
	var r ignoreRule
	st := tier == stTier
	insensitive := st && (runtime.GOOS == "windows" || runtime.GOOS == "darwin")
	deleted, include := false, false
prefixes:
	for {
		switch {
		case !include && strings.HasPrefix(raw, "!"):
			include = true
			raw = raw[1:]
		case tier != gitTier && strings.HasPrefix(raw, "(?i)"):
			insensitive = true
			raw = raw[4:]
		case st && strings.HasPrefix(raw, "(?d)"):
			deleted = true
			raw = raw[4:]
		default:
			break prefixes
		}
	}
	if st && runtime.GOOS == "windows" && escape != '\\' {
		raw = strings.ReplaceAll(raw, "\\", "/")
	}
	if raw == "" || raw == "/" {
		return r, false, nil
	}
	r.Ignored = !include
	r.dirOnly = !st && strings.HasSuffix(raw, "/")
	if r.dirOnly {
		raw = strings.TrimSuffix(raw, "/")
	}
	anchored := strings.HasPrefix(raw, "/") || !st && strings.Contains(raw, "/")
	raw = strings.TrimPrefix(raw, "/")
	if st && strings.HasSuffix(raw, "/") {
		raw += "**"
	}
	var out strings.Builder
	out.WriteString("(?s)^")
	if insensitive {
		out.WriteString("(?i)")
	}
	if !anchored {
		out.WriteString("(?:.*/)?")
	}
	err := writeGlob(&out, []rune(raw), st, escape)
	if err != nil {
		return r, false, err
	}
	if st {
		out.WriteString("(?:/.*)?")
	}
	out.WriteByte('$')
	r.match, err = regexp.Compile(out.String())
	return r, deleted, err
}

func writeGlob(out *strings.Builder, pat []rune, st bool, escape rune) error {
	depth := 0
	for i := 0; i < len(pat); i++ {
		ch := pat[i]
		switch {
		case ch == escape:
			i++
			if i == len(pat) {
				return fmt.Errorf("incomplete escape")
			}
			out.WriteString(regexp.QuoteMeta(string(pat[i])))
		case ch == '*':
			start := i
			for i+1 < len(pat) && pat[i+1] == '*' {
				i++
			}
			// In Git, a double star crosses directories only at component
			// boundaries. In Syncthing it can also span part of a name.
			begin := start == 0 || pat[start-1] == '/'
			slash := i+1 < len(pat) && pat[i+1] == '/'
			recursive := i > start && (st || begin && (slash || i+1 == len(pat)))
			switch {
			case recursive && begin && slash:
				out.WriteString("(?:.*/)?")
				i++
			case recursive:
				out.WriteString(".*")
			default:
				out.WriteString("[^/]*")
			}
		case ch == '?':
			out.WriteString("[^/]")
		case ch == '[':
			end := i + 1
			if end < len(pat) && (pat[end] == '!' || pat[end] == '^') {
				end++
			}
			if end < len(pat) && pat[end] == ']' {
				end++
			}
			for end < len(pat) && pat[end] != ']' {
				if pat[end] == '[' && end+1 < len(pat) && pat[end+1] == ':' {
					for end < len(pat) && pat[end] != ']' {
						end++
					}
				} else if pat[end] == escape {
					end++
				}
				end++
			}
			if end >= len(pat) {
				return fmt.Errorf("unclosed character class")
			}
			value := string(pat[i+1 : end])
			if strings.Contains(value, "/") {
				return fmt.Errorf("path separator in character class")
			}
			if strings.HasPrefix(value, "!") || strings.HasPrefix(value, "^") {
				value = "^/" + value[1:]
			}
			out.WriteString("[" + value + "]")
			i = end
		case st && ch == '{':
			depth++
			out.WriteString("(?:")
		case st && ch == ',' && depth > 0:
			out.WriteByte('|')
		case st && ch == '}' && depth > 0:
			depth--
			out.WriteByte(')')
		default:
			out.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	if depth != 0 {
		return fmt.Errorf("unclosed alternative list")
	}
	return nil
}

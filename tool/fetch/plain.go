package fetch

import (
	"bytes"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// unseen are elements whose content nobody reads.
var unseen = map[string]bool{"script": true, "style": true, "noscript": true, "iframe": true, "noembed": true, "noframes": true}

// inline are elements that do not begin a new line.
var inline = map[string]bool{
	"a": true, "abbr": true, "b": true, "bdi": true, "bdo": true, "cite": true, "code": true, "del": true, "dfn": true, "em": true, "font": true,
	"i": true, "img": true, "ins": true, "kbd": true, "label": true, "mark": true, "q": true, "s": true, "samp": true, "small": true, "span": true,
	"strong": true, "sub": true, "sup": true, "time": true, "tt": true, "u": true, "var": true, "wbr": true,
}

// plain gives the text of a page, with the address behind each link.
func plain(page []byte, base *url.URL) string {
	var out strings.Builder
	link, pre := "", 0
	hide := "" // the element whose content is left out now
	z := html.NewTokenizer(bytes.NewReader(page))
	for {
		kind := z.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind == html.TextToken {
			if hide == "" {
				write(&out, string(z.Text()), pre > 0)
			}
			continue
		}
		if kind == html.CommentToken || kind == html.DoctypeToken {
			continue
		}
		raw, more := z.TagName()
		name := string(raw)
		begins := kind != html.EndTagToken
		switch {
		case hide != "":
			if !begins && name == hide {
				hide = ""
			}
			continue
		case begins && kind == html.StartTagToken && unseen[name]:
			hide = name
			continue
		case name == "a":
			if link != "" {
				out.WriteString(" (" + link + ")")
				link = ""
			}
			for begins && more {
				var key, value []byte
				if key, value, more = z.TagAttr(); string(key) == "href" {
					link = absolute(base, string(value))
				}
			}
		case name == "pre" && begins:
			pre++
		case name == "pre" && pre > 0:
			pre--
		case name == "td" || name == "th":
			if begins {
				write(&out, " | ", false)
			}
			continue
		}
		if !inline[name] {
			newline(&out)
		}
	}
	return strings.TrimSpace(out.String())
}

// write adds a text. Outside pre all white space between two words is one space.
func write(out *strings.Builder, text string, whole bool) {
	if whole {
		out.WriteString(text)
		return
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		if text != "" {
			space(out)
		}
		return
	}
	if strings.TrimLeft(text, " \t\r\n\f") != text {
		space(out)
	}
	out.WriteString(strings.Join(words, " "))
	if strings.TrimRight(text, " \t\r\n\f") != text {
		out.WriteByte(' ')
	}
}

func space(out *strings.Builder) {
	if s := out.String(); s != "" && !strings.HasSuffix(s, " ") && !strings.HasSuffix(s, "\n") {
		out.WriteByte(' ')
	}
}

func newline(out *strings.Builder) {
	if s := out.String(); s != "" && !strings.HasSuffix(s, "\n") {
		out.WriteByte('\n')
	}
}

func absolute(base *url.URL, href string) string {
	u, err := base.Parse(strings.TrimSpace(href))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || strings.HasPrefix(strings.TrimSpace(href), "#") {
		return ""
	}
	return u.String()
}

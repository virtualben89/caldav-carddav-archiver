// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"rsc.io/qr"
)

func itoa(id int64) string { return strconv.FormatInt(id, 10) }

func urlQuery(s string) string { return url.QueryEscape(s) }

// pathID parses the {id} path value; 0 if invalid.
func pathID(r *http.Request) int64 {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// formIDs parses repeated positive integer form values (checkbox lists).
func formIDs(r *http.Request, name string) []int64 {
	var out []int64
	for _, v := range r.PostForm[name] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// qrSVG renders text as an inline SVG QR code (one path, no inline style,
// so it passes the CSP; colors come from app.css).
func qrSVG(text string) (template.HTML, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	const quiet = 4
	var b strings.Builder
	n := c.Size + 2*quiet
	fmt.Fprintf(&b, `<svg class="qr" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" role="img" aria-hidden="true">`, n, n)
	fmt.Fprintf(&b, `<rect class="qr-bg" width="%d" height="%d"/><path class="qr-fg" d="`, n, n)
	for y := range c.Size {
		for x := range c.Size {
			if c.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+quiet, y+quiet)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()), nil //nolint:gosec // generated from integers only, no user text
}

// DiffLine is one line of a line diff.
type DiffLine struct {
	Op   string // " " unchanged, "-" removed, "+" added
	Text string
}

// maxDiffCells bounds the LCS table (int32 cells: 16 MiB).
const maxDiffCells = 4 << 20

// lineDiff computes a minimal line diff (LCS) after trimming the common
// prefix and suffix. Inputs too large for the table degrade to "all removed,
// all added" for the differing middle part, which is still correct.
func lineDiff(a, b string) []DiffLine {
	la := splitLines(a)
	lb := splitLines(b)
	pre := 0
	for pre < len(la) && pre < len(lb) && la[pre] == lb[pre] {
		pre++
	}
	suf := 0
	for suf < len(la)-pre && suf < len(lb)-pre && la[len(la)-1-suf] == lb[len(lb)-1-suf] {
		suf++
	}
	out := make([]DiffLine, 0, len(la)+len(lb))
	for _, l := range la[:pre] {
		out = append(out, DiffLine{" ", l})
	}
	ma, mb := la[pre:len(la)-suf], lb[pre:len(lb)-suf]
	if (len(ma)+1)*(len(mb)+1) > maxDiffCells {
		for _, l := range ma {
			out = append(out, DiffLine{"-", l})
		}
		for _, l := range mb {
			out = append(out, DiffLine{"+", l})
		}
	} else {
		out = append(out, lcsDiff(ma, mb)...)
	}
	for _, l := range la[len(la)-suf:] {
		out = append(out, DiffLine{" ", l})
	}
	return out
}

func lcsDiff(a, b []string) []DiffLine {
	w := len(b) + 1
	t := make([]int32, (len(a)+1)*w) // t[i*w+j] = LCS length of a[i:], b[j:]
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				t[i*w+j] = t[(i+1)*w+j+1] + 1
			} else {
				t[i*w+j] = max(t[(i+1)*w+j], t[i*w+j+1])
			}
		}
	}
	var out []DiffLine
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, DiffLine{" ", a[i]})
			i++
			j++
		case t[(i+1)*w+j] >= t[i*w+j+1]:
			out = append(out, DiffLine{"-", a[i]})
			i++
		default:
			out = append(out, DiffLine{"+", b[j]})
			j++
		}
	}
	for ; i < len(a); i++ {
		out = append(out, DiffLine{"-", a[i]})
	}
	for ; j < len(b); j++ {
		out = append(out, DiffLine{"+", b[j]})
	}
	return out
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

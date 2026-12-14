package db

import (
	"strings"
	"testing"
)

func lit(s string) Piece { return Piece{Kind: Literal, Text: s} }

var (
	run = Piece{Kind: AnyRun}
	one = Piece{Kind: AnyOne}
)

func term(ps ...Piece) NameTerm { return NameTerm{Pieces: ps} }

// describe prints groups as "a|b c" with ! for negated terms and the LIKE pattern shown raw.
func describe(groups [][]NameTerm) string {
	var out []string
	for _, alts := range compileGroups(groups) {
		var terms []string
		for _, t := range alts {
			s := t.pattern
			if t.not {
				s = "!" + s
			}
			terms = append(terms, s)
		}
		out = append(out, strings.Join(terms, "|"))
	}
	return strings.Join(out, " ")
}

func TestCompileTerm(t *testing.T) {
	for _, c := range []struct {
		name string
		term NameTerm
		want string
	}{
		{"contains", term(lit("BEACH")), "%beach%"},
		{"start", NameTerm{Pieces: []Piece{lit("img")}, AnchorStart: true}, "img%"},
		{"end", NameTerm{Pieces: []Piece{lit(".jpg")}, AnchorEnd: true}, "%.jpg"},
		{"both", NameTerm{Pieces: []Piece{lit("img.jpg")}, AnchorStart: true, AnchorEnd: true}, "img.jpg"},
		{"run", term(run, lit(".jpg")), "%.jpg"},
		{"one", term(lit("report-"), one, one), "report-__"},
		{"wildcard is the whole name, anchors mean nothing", NameTerm{Pieces: []Piece{run, lit(".jpg")}, AnchorStart: true}, "%.jpg"},
		{"quoted star is text", term(lit("*.jpg")), "%*.jpg%"},
		{"percent", term(lit("100%")), `%100\%%`},
		{"underscore", term(lit("snake_case")), `%snake\_case%`},
		{"backslash", term(lit(`back\slash`)), `%back\\slash%`},
		{"not", NameTerm{Pieces: []Piece{lit("2019")}, Not: true}, "!%2019%"},
		{"unicode", term(lit("Ünïcode")), "%ünïcode%"},
		{"dotted capital I", term(lit("İ")), "%i̇%"},
		{"text split in pieces", term(lit("sun"), lit("set")), "%sunset%"},
	} {
		if got := describe([][]NameTerm{{c.term}}); got != c.want {
			t.Errorf("%s: pattern %q, want %q", c.name, got, c.want)
		}
	}
	if got := describe([][]NameTerm{{term(lit("a"))}, {term(lit("b")), term(lit("c"))}}); got != "%a% %b%|%c%" {
		t.Errorf("groups: %q", got)
	}
	// terms with no pieces, and the groups they empty, are left out
	if got := describe([][]NameTerm{{term()}, {term(), term(lit("a"))}}); got != "%a%" {
		t.Errorf("empty terms: %q", got)
	}
	if got := describe(nil); got != "" {
		t.Errorf("no groups: %q", got)
	}
}

func TestTrigramExpression(t *testing.T) {
	has := func(s string) NameTerm { return term(lit(s)) }
	not := func(s string) NameTerm { return NameTerm{Pieces: []Piece{lit(s)}, Not: true} }
	for _, c := range []struct {
		name   string
		groups [][]NameTerm
		want   string
		ok     bool
	}{
		{"one literal", [][]NameTerm{{has("beach")}}, `("bea" AND "eac" AND "ach")`, true},
		{"too short", [][]NameTerm{{has("ab")}}, "", false},
		{"one alternative too short", [][]NameTerm{{has("beach"), has("ab")}}, "", false},
		{"negated", [][]NameTerm{{not("beach")}}, "", false},
		{"runs cut by a wildcard", [][]NameTerm{{term(lit("a"), run, lit("b"))}}, "", false},
		{"the useful group", [][]NameTerm{{has("ab")}, {has("beach")}}, `("bea" AND "eac" AND "ach")`, true},
		{"alternatives", [][]NameTerm{{has("abc"), has("xyz1")}}, `("abc") OR ("xyz" AND "yz1")`, true},
		{"runs of one term", [][]NameTerm{{term(lit("abc"), run, lit("def"))}}, `("abc" AND "def")`, true},
		{"the longest group wins", [][]NameTerm{{has("ab")}, {not("x")}, {has("beach")}}, `("bea" AND "eac" AND "ach")`, true},
		{"a negated alternative spoils its group", [][]NameTerm{{has("ab"), has("beach"), not("x")}}, "", false},
		{"longer wins", [][]NameTerm{{has("abcdef")}, {has("ghijklm")}}, `("ghi" AND "hij" AND "ijk" AND "jkl" AND "klm")`, true},
		{"quote doubled", [][]NameTerm{{has(`say"hi"`)}}, `("say" AND "ay""" AND "y""h" AND """hi" AND "hi""")`, true},
		{"two runes", [][]NameTerm{{has("αβ")}}, "", false},
		{"three runes", [][]NameTerm{{has("αβγ")}}, `("αβγ")`, true},
	} {
		got, ok := compileGroups(c.groups).trigram()
		if got != c.want || ok != c.ok {
			t.Errorf("%s: trigram = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

package main

import (
	"fmt"
	"strings"
)

// The menu layout in the ss14 style, palette "пепел" (ash): fixed 78
// columns, no left-edge indent, no background fills or frames. Header is a
// 5-line block ASCII logo on the left and a 5-row info block on the right,
// between dashed rules; one-column buttons ([key] + icon + label); the
// selected row is » + bright bold underlined label; the footer is the plain
// key hint. Colors only on a terminal (ashPalette(false) has no escapes).

const (
	menuWidth    = 78
	menuInfoSep  = 3
	menuMainHint = "↑↓ · Enter · q"
)

var menuInfoLabels = [5]string{"Хост:", "Клиенты:", "Egress:", "Doctor:", "Обновлено:"}

type menuInfo struct {
	Labels [5]string
	Values [5]string
}

type menuPalette struct {
	txt, br, mut, rule, sec string
	accents                 [2]string
	logo                    [3]string
	ptr, key, dot           string
	bold, boldUL, reset     string
}

// ashPalette is "пепел": 2 accents (#A7B2BD, #BFB0BA) and neutrals; no
// escape sequences at all when colored is false.
func ashPalette(colored bool) menuPalette {
	if !colored {
		return menuPalette{}
	}
	fg := func(r, g, b int) string { return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r, g, b) }
	p := menuPalette{
		txt:    fg(223, 226, 230),                                                  // #DFE2E6
		br:     fg(246, 247, 249),                                                  // #F6F7F9
		mut:    fg(160, 166, 174),                                                  // #A0A6AE
		rule:   fg(120, 127, 135),                                                  // #787F87
		sec:    fg(192, 141, 150),                                                  // #C08D96
		logo:   [3]string{fg(201, 208, 214), fg(170, 179, 188), fg(140, 149, 159)}, // #C9D0D6/#AAB3BC/#8C959F
		bold:   "\x1b[1m",
		boldUL: "\x1b[1;4m",
		reset:  "\x1b[0m",
	}
	p.accents = [2]string{fg(167, 178, 189), fg(191, 176, 186)} // #A7B2BD, #BFB0BA
	p.ptr = p.accents[0]
	p.key = p.accents[1]
	p.dot = p.accents[1]
	return p
}

// menuLogo is the 5-line block REFLUX logo (block letters, single space
// between them). Built from fixed-width letters so the columns align.
var menuLogo = buildMenuLogo()

func buildMenuLogo() [5]string {
	letters := [][5]string{
		{ // R
			"████",
			"█  █",
			"████",
			"█ █ ",
			"█  █",
		},
		{ // E
			"████",
			"█   ",
			"███ ",
			"█   ",
			"████",
		},
		{ // F
			"████",
			"█   ",
			"███ ",
			"█   ",
			"█   ",
		},
		{ // L
			"█   ",
			"█   ",
			"█   ",
			"█   ",
			"████",
		},
		{ // U
			"█  █",
			"█  █",
			"█  █",
			"█  █",
			"████",
		},
		{ // X
			"█   █",
			" █ █ ",
			"  █  ",
			" █ █ ",
			"█   █",
		},
	}
	var out [5]string
	for row := 0; row < 5; row++ {
		parts := make([]string, len(letters))
		for i, l := range letters {
			parts[i] = l[row]
		}
		out[row] = strings.Join(parts, " ")
	}
	return out
}

func runeLen(s string) int { return len([]rune(s)) }

// fitWidth cuts plain text to w columns (one rune = one column), adding an
// ellipsis when it does not fit. Never shorter than 4 columns.
func fitWidth(s string, w int) string {
	if w < 4 {
		w = 4
	}
	r := []rune(s)
	if len(r) > w {
		return string(r[:w-1]) + "…"
	}
	return s
}

func menuDashRule() string {
	var b strings.Builder
	for i := 0; i < menuWidth; i++ {
		if i%2 == 1 {
			b.WriteRune(' ')
		} else {
			b.WriteRune('─')
		}
	}
	return b.String()
}

func menuRuleLine(p menuPalette) string {
	return p.rule + menuDashRule() + p.reset
}

func renderMenuHeader(info menuInfo, p menuPalette) []string {
	labels := info.Labels
	if labels == [5]string{} {
		labels = menuInfoLabels
	}
	lw := 0
	for _, l := range menuLogo {
		if n := runeLen(l); n > lw {
			lw = n
		}
	}
	labw := 0
	for _, l := range labels {
		if n := runeLen(l); n > labw {
			labw = n
		}
	}
	avail := menuWidth - lw - 2 - labw - menuInfoSep
	if avail < 4 {
		avail = 4
	}
	var vals [5]string
	vmax := 0
	for i := range labels {
		vals[i] = fitWidth(info.Values[i], avail)
		if n := runeLen(vals[i]); n > vmax {
			vmax = n
		}
	}
	iw := labw + menuInfoSep + vmax
	gap := menuWidth - lw - iw
	if gap < 2 {
		gap = 2
	}
	lines := make([]string, 0, 5)
	logoCols := [5]string{p.logo[0], p.logo[1], p.logo[2], p.logo[1], p.logo[0]}
	for i := 0; i < 5; i++ {
		var b strings.Builder
		row := menuLogo[i]
		b.WriteString(logoCols[i])
		b.WriteString(row)
		b.WriteString(p.reset)
		if pad := lw - runeLen(row); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString(strings.Repeat(" ", gap))
		lab := labels[i]
		b.WriteString(p.accents[i%len(p.accents)])
		b.WriteString(lab)
		b.WriteString(p.reset)
		if pad := labw - runeLen(lab); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString(strings.Repeat(" ", menuInfoSep))
		val := vals[i]
		switch {
		case strings.HasPrefix(val, "●"):
			b.WriteString(p.dot + "●" + p.txt + val[len("●"):])
		case strings.HasPrefix(val, "○"):
			b.WriteString(p.mut + "○" + p.txt + val[len("○"):])
		default:
			b.WriteString(p.txt + val)
		}
		b.WriteString(p.reset)
		lines = append(lines, b.String())
	}
	return lines
}

func renderSectionHeader(title string, p menuPalette) string {
	label := fitWidth(title, menuWidth-2)
	n := menuWidth - runeLen(label) - 1
	if n < 0 {
		n = 0
	}
	return p.sec + label + p.reset + " " + p.rule + strings.Repeat("─", n) + p.reset
}

func renderMenuSections(m *menuModel, p menuPalette) []string {
	var lines []string
	itemNo := 0
	for si, sec := range m.Sections {
		if len(sec.Items) == 0 {
			continue
		}
		if si > 0 && len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, renderSectionHeader(sec.Title, p))
		for ii, item := range sec.Items {
			selected := si == m.Section && ii == m.Selected
			tag := p.key + p.bold + "[" + item.Key + "]" + p.reset
			iconCol := p.accents[itemNo%len(p.accents)]
			icon := iconCol + item.Icon + p.reset
			label := fitWidth(item.Label, menuWidth-8-runeLen(item.Key))
			if selected {
				lines = append(lines, p.ptr+"»"+p.reset+" "+tag+" "+icon+"  "+p.br+p.boldUL+label+p.reset)
			} else {
				lines = append(lines, "  "+tag+" "+icon+"  "+p.txt+label+p.reset)
			}
			itemNo++
		}
	}
	return lines
}

func renderFrame(info menuInfo, body []string, footer string, p menuPalette) string {
	lines := make([]string, 0, len(body)+10)
	lines = append(lines, menuRuleLine(p))
	lines = append(lines, renderMenuHeader(info, p)...)
	lines = append(lines, menuRuleLine(p))
	lines = append(lines, body...)
	lines = append(lines, p.mut+fitWidth(footer, menuWidth)+p.reset)
	return strings.Join(lines, "\n") + "\n"
}

// renderMainFrame draws the main menu: banner header, sections, footer.
func renderMainFrame(m *menuModel, p menuPalette) string {
	return renderFrame(m.Info, renderMenuSections(m, p), menuMainHint, p)
}

// renderPanelFrame draws a sub-screen (result, confirmation, picker): the
// same banner/header, a section title and plain text lines, then the hint.
func renderPanelFrame(m *menuModel, title string, lines []string, footer string, p menuPalette) string {
	body := []string{renderSectionHeader(title, p)}
	for _, line := range lines {
		line = fitWidth(line, menuWidth)
		if line == "" {
			body = append(body, "")
			continue
		}
		body = append(body, p.txt+line+p.reset)
	}
	return renderFrame(m.Info, body, footer, p)
}

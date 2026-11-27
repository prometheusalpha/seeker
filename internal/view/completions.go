package view

import (
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"seeker/internal/icons"
)

// completionList is the editor's completions as mygo's DefaultCompletions
// draws them, with the sidebar's icons in place of its letters: its `{}`
// for a table is two letters wide, which the default leaves no room for.
func completionList(c *ui.Context, panel ui.Element, m *editor.CompletionMenu) {
	t := c.Theme()
	ct := m.Theme()
	font := m.Font()
	lh := m.LineHeight()
	panel.Background(t.Surface).Border(1, t.Border).Radius(t.Radius).Shadow(0, 4, 16, 0, ui.RGBA(0, 0, 0, 0.2)).
		Padding(t.Space(1)).MaxHeight(lh*9 + t.Space(2)).MinWidth(t.Space(60)).MaxWidth(t.Space(150))
	items := m.Items()
	panel.Children(func() {
		ui.Scroll(c).Key("rows").MaxHeight(lh * 9).Children(func() {
			for i, it := range items {
				if i >= maxCompletionRows {
					break
				}
				row := m.Item(i).Row().Justify(ui.Start).Gap(t.Space(2)).AlignItems(ui.Center).Padding(t.Space(0.5), t.Space(1.5)).
					Radius(t.Radius - 2).Height(lh + 2)
				if i == m.Selected() {
					row.Background(t.Accent.Alpha(0.18))
				}
				row.Children(func() {
					color := ct.TokenColor(it.Kind.Token())
					if ico := completionIcon(it); ico != nil {
						ui.Icon(c, ico).FontSize(font.Size).TextColor(color).Shrink(0)
					} else {
						ui.Text(c, it.Kind.Icon()).Font("monospace").FontSize(font.Size - 1).TextColor(color).Width(t.Space(3))
					}
					ui.Text(c, it.Label).Font(font.Family).FontSize(font.Size).TextColor(ct.Text).SingleLine().Shrink(1)
					if it.Detail != "" {
						ui.Text(c, it.Detail).FontSize(font.Size - 1).TextColor(t.TextMuted).SingleLine().Shrink(1).Grow(1).TextAlign(ui.End)
					}
				})
			}
		})
		if s := m.Selected(); s < len(items) && items[s].Documentation != "" {
			ui.Box(c).Height(1).Background(t.Border).Margin(t.Space(1), 0)
			ui.Text(c, items[s].Documentation).FontSize(t.FontSize-1).TextColor(t.TextMuted).MaxWidth(t.Space(140)).Padding(t.Space(0.5), t.Space(1.5))
		}
	})
}

// maxCompletionRows is mygo's bound on the rows the list builds.
const maxCompletionRows = 200

// completionIcon is the icon of the kinds of completion the SQL editor
// offers (tableItems, columnItem, snippets, keywords), as the sidebar
// shows the same things; nil for a kind it never offers, which keeps
// mygo's letter.
func completionIcon(it editor.Completion) *ui.SVG {
	switch it.Kind {
	case editor.CompletionModule:
		switch it.Detail {
		case "view", "materialized view":
			return icons.Eye
		case "CTE":
			return icons.Layers
		}
		return icons.Table
	case editor.CompletionField:
		return icons.Columns
	case editor.CompletionSnippet:
		return icons.Braces
	case editor.CompletionKeyword:
		return icons.CaseSensitive
	}
	return nil
}

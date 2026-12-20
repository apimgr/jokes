package httputil

import (
	"fmt"
	"html"
	"strings"

	htmlparse "golang.org/x/net/html"
)

// HTML2TextConverter renders server-produced HTML as readable terminal text.
func HTML2TextConverter(source string, width int) string {
	if width <= 0 {
		width = 80
	}
	document, err := htmlparse.Parse(strings.NewReader(source))
	if err != nil {
		return strings.TrimSpace(htmlparseText(source))
	}
	var output strings.Builder
	convertNode(&output, document, width, 0)
	return strings.TrimSpace(output.String()) + "\n"
}

func htmlparseText(source string) string {
	var output strings.Builder
	insideTag := false
	for _, r := range source {
		switch r {
		case '<':
			insideTag = true
		case '>':
			insideTag = false
			output.WriteByte(' ')
		default:
			if !insideTag {
				output.WriteRune(r)
			}
		}
	}
	return output.String()
}

func convertNode(output *strings.Builder, node *htmlparse.Node, width, indent int) {
	if node.Type == htmlparse.TextNode {
		text := normalizeText(node.Data)
		if text != "" {
			output.WriteString(text)
		}
		return
	}
	if node.Type != htmlparse.ElementNode {
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			convertNode(output, child, width, indent)
		}
		return
	}
	switch node.Data {
	case "script", "style", "form", "button", "input", "select", "textarea", "noscript", "svg":
		return
	case "h1":
		text := strings.ToUpper(inlineText(node))
		appendBlock(output, strings.Repeat("═", min(width, max(8, len([]rune(text)))))+"\n"+text+"\n"+strings.Repeat("═", min(width, max(8, len([]rune(text))))), width)
	case "h2":
		appendBlock(output, "─── "+inlineText(node)+" ───", width)
	case "h3", "h4", "h5", "h6":
		appendBlock(output, "► "+inlineText(node), width)
	case "p":
		appendBlock(output, inlineText(node), width)
	case "div", "section", "article", "header", "footer", "main", "nav", "aside":
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			convertNode(output, child, width, indent)
		}
	case "ul", "ol":
		ordered := node.Data == "ol"
		index := 0
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			if child.Type != htmlparse.ElementNode || child.Data != "li" {
				convertNode(output, child, width, indent)
				continue
			}
			index++
			prefix := "• "
			if ordered {
				prefix = fmt.Sprintf("%d. ", index)
			}
			appendBlock(output, strings.Repeat(" ", indent)+prefix+inlineText(child), width)
		}
	case "li":
		appendBlock(output, strings.Repeat(" ", indent)+"• "+inlineText(node), width)
	case "pre":
		for _, line := range strings.Split(textContent(node), "\n") {
			output.WriteString("    " + strings.TrimRight(line, " \t") + "\n")
		}
		output.WriteByte('\n')
	case "blockquote":
		for _, line := range wrapText(inlineText(node), max(20, width-2)) {
			appendBlock(output, "│ "+line, width)
		}
	case "table":
		convertTable(output, node, width)
	case "hr":
		appendBlock(output, strings.Repeat("─", min(width, 80)), width)
	case "br":
		output.WriteByte('\n')
	default:
		if node.Data == "a" {
			output.WriteString(inlineText(node))
			return
		}
		if node.Data == "strong" || node.Data == "b" {
			output.WriteString("*" + inlineText(node) + "*")
			return
		}
		if node.Data == "em" || node.Data == "i" {
			output.WriteString("_" + inlineText(node) + "_")
			return
		}
		if node.Data == "code" {
			output.WriteString("`" + inlineText(node) + "`")
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			convertNode(output, child, width, indent)
		}
	}
}

func inlineText(node *htmlparse.Node) string {
	var output strings.Builder
	var walk func(*htmlparse.Node)
	walk = func(current *htmlparse.Node) {
		if current.Type == htmlparse.TextNode {
			rawText := html.UnescapeString(current.Data)
			text := normalizeText(rawText)
			if text != "" {
				currentText := output.String()
				leadingSpace := strings.TrimLeft(rawText, " \t\r\n") != rawText
				trailingSpace := strings.TrimRight(rawText, " \t\r\n") != rawText
				if output.Len() > 0 && leadingSpace && !strings.HasSuffix(currentText, " ") {
					output.WriteByte(' ')
					currentText = output.String()
				}
				insideInline := (strings.HasSuffix(currentText, "*") && strings.Count(currentText, "*")%2 == 1) ||
					(strings.HasSuffix(currentText, "_") && strings.Count(currentText, "_")%2 == 1) ||
					(strings.HasSuffix(currentText, "`") && strings.Count(currentText, "`")%2 == 1)
				if output.Len() > 0 && !leadingSpace && !insideInline && !strings.HasSuffix(currentText, " ") {
					output.WriteByte(' ')
				}
				output.WriteString(text)
				if trailingSpace {
					output.WriteByte(' ')
				}
			}
			return
		}
		if current.Type == htmlparse.ElementNode {
			switch current.Data {
			case "a":
				for child := current.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				if href := attribute(current, "href"); href != "" {
					output.WriteString(" [" + href + "]")
				}
				return
			case "strong", "b":
				output.WriteByte('*')
				for child := current.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				output.WriteByte('*')
				return
			case "em", "i":
				output.WriteByte('_')
				for child := current.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				output.WriteByte('_')
				return
			case "code":
				output.WriteByte('`')
				for child := current.FirstChild; child != nil; child = child.NextSibling {
					walk(child)
				}
				output.WriteByte('`')
				return
			case "br":
				output.WriteByte('\n')
				return
			}
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.Join(strings.Fields(output.String()), " ")
}

func textContent(node *htmlparse.Node) string {
	var output strings.Builder
	var walk func(*htmlparse.Node)
	walk = func(current *htmlparse.Node) {
		if current.Type == htmlparse.TextNode {
			output.WriteString(current.Data)
			return
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return html.UnescapeString(output.String())
}

func attribute(node *htmlparse.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return strings.TrimSpace(attr.Val)
		}
	}
	return ""
}

func normalizeText(value string) string {
	return strings.Join(strings.Fields(html.UnescapeString(value)), " ")
}

func appendBlock(output *strings.Builder, text string, width int) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if output.Len() > 0 {
		current := output.String()
		if !strings.HasSuffix(current, "\n\n") {
			if strings.HasSuffix(current, "\n") {
				output.WriteByte('\n')
			} else {
				output.WriteString("\n\n")
			}
		}
	}
	lines := wrapText(text, width)
	output.WriteString(strings.Join(lines, "\n"))
	output.WriteByte('\n')
}

func wrapText(text string, width int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	line := ""
	for _, word := range words {
		if line == "" {
			line = word
		} else if len([]rune(line))+1+len([]rune(word)) <= width {
			line += " " + word
		} else {
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func convertTable(output *strings.Builder, table *htmlparse.Node, width int) {
	var rows [][]string
	var collect func(*htmlparse.Node)
	collect = func(node *htmlparse.Node) {
		if node.Type == htmlparse.ElementNode && node.Data == "tr" {
			var cells []string
			for cell := node.FirstChild; cell != nil; cell = cell.NextSibling {
				if cell.Type == htmlparse.ElementNode && (cell.Data == "td" || cell.Data == "th") {
					cells = append(cells, inlineText(cell))
				}
			}
			if len(cells) > 0 {
				rows = append(rows, cells)
			}
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			collect(child)
		}
	}
	collect(table)
	for index, row := range rows {
		appendBlock(output, "│ "+strings.Join(row, " │ ")+" │", width)
		if index == 0 {
			appendBlock(output, "─"+strings.Repeat("┼", len(row))+"─", width)
		}
	}
}

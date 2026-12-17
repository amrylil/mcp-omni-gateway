package rag

import "strings"

// ChunkText splits a document into paragraph-aware overlapping chunks suitable for PostgreSQL pgvector indexing.
func ChunkText(text string, maxChars, overlap int) []string {
	clean := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if clean == "" {
		return nil
	}
	if maxChars <= 0 {
		maxChars = 1000
	}
	if overlap < 0 || overlap >= maxChars {
		overlap = maxChars / 5
	}

	paragraphs := strings.Split(clean, "\n\n")
	var chunks []string
	var cur strings.Builder

	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			chunks = append(chunks, s)
		}
		cur.Reset()
	}

	for _, rawPara := range paragraphs {
		para := strings.TrimSpace(rawPara)
		if para == "" {
			continue
		}

		if len([]rune(para)) > maxChars {
			flush()
			runes := []rune(para)
			step := maxChars - overlap
			if step <= 0 {
				step = maxChars
			}
			for start := 0; start < len(runes); start += step {
				end := start + maxChars
				if end > len(runes) {
					end = len(runes)
				}
				if piece := strings.TrimSpace(string(runes[start:end])); piece != "" {
					chunks = append(chunks, piece)
				}
				if end == len(runes) {
					break
				}
			}
			continue
		}

		if cur.Len() > 0 && len([]rune(cur.String()))+2+len([]rune(para)) > maxChars {
			prev := strings.TrimSpace(cur.String())
			flush()
			if overlap > 0 {
				prevRunes := []rune(prev)
				if len(prevRunes) > overlap {
					cur.WriteString(string(prevRunes[len(prevRunes)-overlap:]))
				} else {
					cur.WriteString(prev)
				}
				cur.WriteString("\n\n")
			}
		} else if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(para)
	}

	flush()
	return chunks
}

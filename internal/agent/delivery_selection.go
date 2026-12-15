package agent

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"bqagent/internal/taskstate"
)

const maxReviewWorkBytes = 24 << 10

// Select from a snapshot. A new draft or correction may need different evidence.
// Matching later uses only these same excerpts, never the unfiltered history.
// Return false if the budget excluded every relevant result.
func (r *deliveryReview) selectWork(work []deliveryObservation, task *taskstate.State, budget int) bool {
	outputs := make(map[string]bool)
	queryParts := []string{r.Request, r.Goal, r.Draft}
	queryParts = append(queryParts, r.Corrections...)
	for _, item := range r.Items {
		queryParts = append(queryParts, item.Text)
		if item.Output != "" {
			outputs[r.absolute(item.Output)] = true
		}
	}
	query := strings.ToLower(strings.Join(queryParts, "\n"))
	terms := reviewTerms(query)
	// Single-character labels such as 甲 in CSV rows can occur inside
	// longer words in the request. Only match them as standalone data.
	for _, ch := range query {
		if unicode.Is(unicode.Han, ch) {
			terms[string(ch)] = true
		}
	}
	commands := make(map[string]bool)
	if task != nil {
		for _, v := range task.Verification {
			commands[v.Command] = true
		}
	}

	type candidate struct {
		index, priority, score int
		observation            deliveryObservation
	}
	var candidates []candidate
	changed := make(map[string]bool)
	for i, o := range slices.Backward(work) {
		path := r.absolute(o.Path)
		if o.Path != "" && changed[path] {
			continue
		}
		output := o.Path != "" && outputs[path]
		body := &o.Result
		if o.Tool == "write_file" || o.Tool == "edit_file" {
			// Discard receipts and invalidate older reads even if the latest
			// change is empty or cannot fit in this review.
			changed[path] = true
			if !output {
				continue
			}
			o.Result = ""
			body = &o.Saved
		}
		if strings.TrimSpace(*body) == "" {
			continue
		}
		verify := o.Command != "" && (commands[o.Command] || classifyBash(o.Command) == bashVerify)
		priority := 0
		switch {
		case output:
			priority = 3
		case verify:
			priority = 2
		case o.Path != "" && strings.Contains(query, strings.ToLower(filepath.Base(o.Path))):
			priority = 1
		}
		excerpts, score := terms.excerpts(*body, verify)
		if priority == 0 && score == 0 && terms.score(o.Command) == 0 {
			continue
		}
		r.Omitted = r.Omitted || len(*body) != len(excerpts[0]) || len(o.Command) > 512
		o.Command = truncateTextMiddle(o.Command, 512)
		*body, o.Excerpts = excerpts[0], excerpts[1:]
		candidates = append(candidates, candidate{i, priority, score, o})
	}

	// Rank keyword hits by distinct matches. Otherwise prefer recent evidence.
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.priority == 0 && b.priority == 0 {
			return b.score - a.score
		}
		return b.priority - a.priority
	})
	seen := make(map[string]bool)
	var selected []candidate
	for _, c := range candidates {
		encoded, _ := json.Marshal(c.observation)
		if seen[string(encoded)] {
			continue
		}
		if len(encoded)+1 > budget && len(c.observation.Excerpts) > 0 {
			c.observation.Excerpts = nil
			encoded, _ = json.Marshal(c.observation)
		}
		if len(encoded)+1 <= budget && !seen[string(encoded)] {
			selected = append(selected, c)
			budget -= len(encoded) + 1
			seen[string(encoded)] = true
		}
	}
	slices.SortFunc(selected, func(a, b candidate) int { return a.index - b.index })
	for _, c := range selected {
		r.Work = append(r.Work, c.observation)
	}
	r.Omitted = r.Omitted || len(r.Work) < len(work)
	return len(candidates) == 0 || len(selected) > 0
}

var reviewWord = regexp.MustCompile(`[\p{Han}]+|[\p{Latin}\pN_]+|[\pL]+`)

type reviewVocabulary map[string]bool

// Overlapping Han pairs allow a term to match inside an unsegmented sentence.
func reviewTerms(text string) reviewVocabulary {
	terms := make(reviewVocabulary)
	for _, word := range reviewWord.FindAllString(strings.ToLower(text), -1) {
		first, _ := utf8.DecodeRuneInString(word)
		if !unicode.Is(unicode.Han, first) {
			switch word {
			case "the", "and", "for", "with", "from", "this", "that", "are", "was":
				continue
			}
			if len(word) >= 3 || (len(word) == 2 && unicode.IsDigit(first)) {
				terms[word] = true
			}
			continue
		}
		chars := []rune(word)
		for i := 1; i < len(chars); i++ {
			terms[string(chars[i-1:i+1])] = true
		}
		if len(chars) == 1 {
			terms[word] = true
		}
	}
	return terms
}

func (terms reviewVocabulary) score(text string) int {
	score := 0
	for word := range reviewTerms(text) {
		if terms[word] {
			score++
		}
	}
	return score
}

// Keep distant hits separate. Overlap windows slightly so a short quote
// straddling a boundary can still be cited verbatim.
func (terms reviewVocabulary) excerpts(text string, preferTail bool) ([]string, int) {
	const window = 2048
	if len(text) <= 2*window {
		return []string{text}, terms.score(text)
	}
	type span struct{ start, end, score int }
	var spans []span
	for start := 0; ; {
		end := min(start+window, len(text))
		for end > start+window-utf8.UTFMax && end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		spans = append(spans, span{start, end, terms.score(text[start:end])})
		if end == len(text) {
			break
		}
		start = end - 128
		for start < end && !utf8.RuneStart(text[start]) {
			start++
		}
	}
	if preferTail {
		slices.Reverse(spans)
	}
	slices.SortStableFunc(spans, func(a, b span) int { return b.score - a.score })
	best := spans[0]
	out := []string{text[best.start:best.end]}
	if other := spans[1]; other.score > 0 {
		if other.start >= best.end || other.end <= best.start {
			out = append(out, text[other.start:other.end])
		} else {
			out[0] = text[min(best.start, other.start):max(best.end, other.end)]
		}
	}
	return out, best.score
}

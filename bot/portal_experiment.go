package bot

import (
	"encoding/json"
	"fmt"
	"strings"
)

type portalExperiment struct {
	FAQ             []string      `json:"faq,omitempty"`
	Rounds          []portalRound `json:"rounds,omitempty"`
	Diagnostics     []string      `json:"diagnostics,omitempty"`
	Status          []string      `json:"status,omitempty"`
	FAQDelivered    bool          `json:"faqDelivered,omitempty"`
	RoundsDelivered int           `json:"roundsDelivered,omitempty"`
}

type portalRound struct {
	Selected   int        `json:"selected"`
	Candidates [][]string `json:"candidates,omitempty"`
	Reply      []string   `json:"reply,omitempty"`
}

func (value *portalExperiment) append(kind string, data json.RawMessage, progress func(string) error, locale string) error {
	switch kind {
	case "data-pybot-debug":
		value.Diagnostics = append(value.Diagnostics, string(data))
	case "data-pybot-status":
		value.Status = append(value.Status, string(data))
	case "data-pybot-faq", "data-pybot-round":
		var fragment struct {
			Round, Candidate, Fragment, Selected int
			Area, Text                           string
			Complete                             bool
		}
		if err := json.Unmarshal(data, &fragment); err != nil {
			return err
		}
		appendText := func(parts *[]string) error {
			if fragment.Fragment != len(*parts) {
				return fmt.Errorf("out-of-order PyBot fragment %d", fragment.Fragment)
			}
			*parts = append(*parts, fragment.Text)
			return nil
		}
		if kind == "data-pybot-faq" {
			if fragment.Complete {
				if progress != nil && len(value.FAQ) > 0 && !value.FAQDelivered {
					if err := progress("FAQ\n" + strings.Join(value.FAQ, "")); err != nil {
						return err
					}
					value.FAQDelivered = true
				}
				return nil
			}
			return appendText(&value.FAQ)
		}
		if fragment.Area == "meta" && fragment.Round == len(value.Rounds)+1 {
			value.Rounds = append(value.Rounds, portalRound{Selected: fragment.Selected})
			return nil
		}
		if fragment.Round < 1 || fragment.Round != len(value.Rounds) {
			return fmt.Errorf("out-of-order PyBot round %d", fragment.Round)
		}
		round := &value.Rounds[fragment.Round-1]
		switch {
		case fragment.Area == "end":
			if progress != nil && fragment.Round > value.RoundsDelivered {
				if err := progress(portalRoundText(*round, fragment.Round, locale)); err != nil {
					return err
				}
				value.RoundsDelivered = fragment.Round
			}
			return nil
		case fragment.Area == "reply":
			return appendText(&round.Reply)
		case fragment.Area == "candidate" && fragment.Candidate >= 0 && fragment.Candidate <= len(round.Candidates):
			if fragment.Candidate == len(round.Candidates) {
				round.Candidates = append(round.Candidates, nil)
			}
			return appendText(&round.Candidates[fragment.Candidate])
		}
		return fmt.Errorf("invalid PyBot round fragment")
	}
	return nil
}

func portalRoundText(round portalRound, number int, locale string) string {
	heading := "思考过程"
	if locale == "en" {
		heading = "Thinking process"
	}
	var text strings.Builder
	fmt.Fprintf(&text, "PyBot · %s · %d", heading, number)
	for i, parts := range round.Candidates {
		selected := ""
		if i == round.Selected {
			selected = " ✓"
		}
		fmt.Fprintf(&text, "\n%d%s\n%s", i+1, selected, strings.Join(parts, ""))
	}
	reply := strings.Join(round.Reply, "")
	if reply != "" && (round.Selected < 0 || round.Selected >= len(round.Candidates) ||
		reply != strings.Join(round.Candidates[round.Selected], "")) {
		fmt.Fprintf(&text, "\n%s", reply)
	}
	return text.String()
}

func (value *portalExperiment) sections(answer, locale string) []string {
	var sections []string
	if len(value.FAQ) > 0 && !value.FAQDelivered {
		sections = append(sections, "FAQ\n"+strings.Join(value.FAQ, ""))
	}
	for index := value.RoundsDelivered; index < len(value.Rounds); index++ {
		sections = append(sections, portalRoundText(value.Rounds[index], index+1, locale))
	}
	response, diagnostic, status := "正文", "诊断", "生成状态"
	if locale == "en" {
		response, diagnostic, status = "Answer", "Diagnostics", "Generation status"
	}
	if len(value.Diagnostics) > 0 {
		sections = append(sections, "PyBot · "+diagnostic+"\n"+strings.Join(value.Diagnostics, "\n"))
	}
	if len(value.Status) > 0 {
		sections = append(sections, "PyBot · "+status+"\n"+strings.Join(value.Status, "\n"))
	}
	if answer != "" {
		sections = append(sections, "PyBot · "+response+"\n"+answer)
	}
	return sections
}

func portalReplySegments(text string) []string {
	const limit = 500
	runes := []rune(text)
	result := make([]string, 0, (len(runes)+limit-1)/limit)
	for len(runes) > 0 {
		count := min(len(runes), limit)
		result = append(result, string(runes[:count]))
		runes = runes[count:]
	}
	return result
}

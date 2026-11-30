package decision

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	ssnPattern = regexp.MustCompile(`(?i)\b(?:[0-9]{3}-[0-9]{2}-[0-9]{4}|(?:ssn|social[ _-]security[ _-]number)["']?[ \t:#=]+["']?[0-9]{9})\b`)
	// Common printed groupings include 4-4-4-4, 4-4-4-4-3 and 4-6-5.
	cardPattern = regexp.MustCompile(`\b(?:[0-9]{13,19}|[0-9]{4}(?:[ -][0-9]{4}){3}[ -][0-9]{3}|[0-9]{4}(?:[ -][0-9]{4}){2}[ -][0-9]{1,7}|[0-9]{4}[ -][0-9]{6}[ -][0-9]{4,5})\b`)
	separators  = strings.NewReplacer("-", "", " ", "")
)

// maskIdentifiers keeps an equality-preserving reference within this input.
// Only the masked text and the names of confirmed rules leave this function.
func maskIdentifiers(text string) (string, map[string]bool) {
	hits := make(map[string]bool)
	references := make(map[string]string)
	marker := func(rule, kind, digits string) string {
		hits[rule] = true
		if ref, ok := references[digits]; ok {
			return ref
		}
		ref := "[" + kind + " " + strconv.Itoa(len(references)+1) + "]"
		references[digits] = ref
		return ref
	}
	text = ssnPattern.ReplaceAllStringFunc(text, func(match string) string {
		label, digits := "", match
		if match[0] < '0' || match[0] > '9' {
			label, digits = match[:len(match)-9], match[len(match)-9:]
		} else {
			digits = separators.Replace(match)
		}
		if digits[:3] == "000" || digits[:3] == "666" || digits[0] == '9' || digits[3:5] == "00" || digits[5:] == "0000" {
			return match
		}
		return label + marker("government_id", "US SSN", digits)
	})
	text = cardPattern.ReplaceAllStringFunc(text, func(match string) string {
		digits := separators.Replace(match)
		if cardFormat(digits) && luhn(digits) {
			return marker("financial", "payment card", digits)
		}
		// A grouped 16-digit card followed by a three-digit security code
		// also looks like a grouped 19-digit card. Check the shorter PAN.
		if cut := strings.LastIndexAny(match, " -"); len(digits) == 19 && cut >= 0 && len(match[cut+1:]) == 3 {
			if pan := digits[:16]; cardFormat(pan) && luhn(pan) {
				return marker("financial", "payment card", pan) + match[cut:]
			}
		}
		return match
	})
	return text, hits
}

// cardFormat checks common issuer prefixes and lengths before the checksum.
// The candidate pattern guarantees at least 13 digits.
func cardFormat(digits string) bool {
	n := len(digits)
	first2, first3, first4 := digits[:2], digits[:3], digits[:4]
	switch {
	case digits[0] == '4': // Visa
		return n == 13 || n == 16 || n == 19
	case first2 >= "51" && first2 <= "55", first4 >= "2221" && first4 <= "2720": // Mastercard
		return n == 16
	case first2 == "34", first2 == "37": // American Express
		return n == 15
	case first3 >= "300" && first3 <= "305", first4 == "3095", first2 == "36", first2 == "38", first2 == "39": // Diners Club
		return n == 14
	case first4 == "6011", first2 == "65", first3 >= "644" && first3 <= "649", // Discover
		first4 >= "3528" && first4 <= "3589", first2 == "62": // JCB and UnionPay
		return n >= 16 && n <= 19
	}
	return false
}

func luhn(digits string) bool {
	total := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		n := int(digits[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		total += n
		double = !double
	}
	return total%10 == 0
}

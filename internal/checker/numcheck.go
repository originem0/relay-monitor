package checker

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var numRe = regexp.MustCompile(`-?\d+\.?\d*`)

func hasNumericAnswer(text string) bool {
	clean := strings.TrimSpace(text)
	return numRe.MatchString(clean) && !strings.HasPrefix(clean, "[") && !strings.Contains(clean, "://")
}

// CheckNum compares the numerical answer to the expected value.
func CheckNum(text string, expected float64, tol float64) bool {
	if !hasNumericAnswer(text) {
		return false
	}
	clean := strings.TrimSpace(text)
	clean = strings.Trim(clean, "$")
	clean = strings.TrimSpace(clean)

	if v, err := strconv.ParseFloat(clean, 64); err == nil {
		return math.Abs(v-expected) < tol
	}

	// In an explanation the final numerical answer takes precedence over
	// intermediate values, including a value the model explicitly rejects.
	numbers := numRe.FindAllString(clean, -1)
	if len(numbers) == 0 {
		return false
	}
	v, err := strconv.ParseFloat(numbers[len(numbers)-1], 64)
	return err == nil && math.Abs(v-expected) < tol
}

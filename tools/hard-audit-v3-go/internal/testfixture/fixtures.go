// Package testfixture contains public synthetic test data, never operational authority.
package testfixture

import "bytes"

type Case struct {
	Bundle, Registry, Observation, ExpectedProjection []byte
}

func clone(c Case) Case {
	return Case{append([]byte(nil), c.Bundle...), append([]byte(nil), c.Registry...), append([]byte(nil), c.Observation...), append([]byte(nil), c.ExpectedProjection...)}
}

func Synthetic() Case { return clone(literalCases[0]) }
func Incident() Case  { return clone(literalCases[1]) }
func GoBoundary(attempt uint8) Case {
	if attempt < 1 || attempt > 3 {
		panic("testfixture: attempt must be 1..3")
	}
	return clone(literalCases[int(attempt)+1])
}

// Mutate accepts only the reviewed Task1 dimensions. A changed case deliberately
// has no positive expected projection; later semantic tests provide independent
// rejection expectations. It never borrows or mutates the caller's storage.
func Mutate(c Case, dimension string) Case {
	m := clone(c)
	m.ExpectedProjection = nil
	switch dimension {
	case "wire-trailing-lf":
		m.Bundle = append(m.Bundle, '\n')
	case "wire-bool-version":
		m.Bundle = bytes.Replace(m.Bundle, []byte(`"version":2`), []byte(`"version":true`), 1)
	case "registry-extra-key":
		m.Registry = bytes.Replace(m.Registry, []byte(`{`), []byte(`{"aaa_extra":true,`), 1)
	case "observation-missing":
		m.Observation = []byte("null")
	default:
		panic("testfixture: unknown mutation dimension")
	}
	return m
}

/*
Copyright 2019 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package stripsecrets

import (
	"strings"
)

//nolint:gosec // G101: these are the names of flags, not credentials.
const (
	whitespaceSeparators     = " \t\n\r"
	keyArg                   = "--key="
	keyFileArg               = "--keyfile="
	secretArg                = "secret="
	dhchapSecretArg          = "--dhchap-secret"
	dhchapCtrlSecretArg      = "--dhchap-ctrl-secret"
	optionsArgSeparator      = ','
	strippedValue            = "***stripped***"
	strippedKey              = "--key=***stripped***"
	strippedKeyFile          = "--keyfile=***stripped***"
	strippedSecret           = "secret=***stripped***"
	strippedDhchapSecret     = dhchapSecretArg + " " + strippedValue
	strippedDhchapCtrlSecret = dhchapCtrlSecretArg + " " + strippedValue
)

// InArgs strips values of either "--key"/"--keyfile" or "secret=", and the
// values of the flags that carry their secret in the next argument, such as
// "--dhchap-secret". `args` is left unchanged.
// Expects only one occurrence of either "--key"/"--keyfile" or "secret=".
func InArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)

	stripFlagValues(out)

	if !stripKey(out) {
		stripSecret(out)
	}

	return out
}

// stripFlagValues drops the value of every flag that carries its secret in the
// next argument instead of after an "=", so the flag itself stays readable.
func stripFlagValues(args []string) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == dhchapSecretArg || args[i] == dhchapCtrlSecretArg {
			args[i+1] = strippedValue
		}
	}
}

func stripKey(out []string) bool {
	for i := range out {
		if strings.HasPrefix(out[i], keyArg) {
			out[i] = strippedKey

			return true
		}

		if strings.HasPrefix(out[i], keyFileArg) {
			out[i] = strippedKeyFile

			return true
		}
	}

	return false
}

func stripSecret(out []string) bool {
	for i := range out {
		arg := out[i]
		before, after, ok := strings.Cut(arg, secretArg)

		if !ok {
			continue
		}

		end := strings.IndexByte(after, optionsArgSeparator)

		out[i] = before + strippedSecret
		if end != -1 {
			out[i] += after[end:]
		}

		return true
	}

	return false
}

// inTextMarker describes one of the arguments that carry a secret, as it can
// appear inside free text such as the stderr of a command that echoed its own
// arguments.
type inTextMarker struct {
	arg      string
	stripped string
	// valueSeparators holds the bytes that end the secret value. A comma only
	// ends the value of "secret=", where it separates it from the next option.
	valueSeparators string
	// whitespaceSeparated marks a flag that carries its value in the next
	// word, so any run of whitespace after the flag separates the two.
	whitespaceSeparated bool
}

var inTextMarkers = []inTextMarker{
	{arg: keyArg, stripped: strippedKey, valueSeparators: whitespaceSeparators},
	{arg: keyFileArg, stripped: strippedKeyFile, valueSeparators: whitespaceSeparators},
	{arg: secretArg, stripped: strippedSecret, valueSeparators: " \t\n\r,"},
	{
		arg:                 dhchapSecretArg,
		stripped:            strippedDhchapSecret,
		valueSeparators:     whitespaceSeparators,
		whitespaceSeparated: true,
	},
	{
		arg:                 dhchapCtrlSecretArg,
		stripped:            strippedDhchapCtrlSecret,
		valueSeparators:     whitespaceSeparators,
		whitespaceSeparated: true,
	},
}

// InText strips values of either "--key", "--keyfile" or "secret=" from free
// text. It is meant for output that repeats command line arguments, such as the
// stderr of a command that echoes its own arguments when it fails. Every
// occurrence is stripped, unlike InArgs, which expects a single one. The text is
// walked once, so the cost stays linear in the length of the output.
func InText(text string) string {
	var out strings.Builder
	out.Grow(len(text))

	for i := 0; i < len(text); {
		marker, found := inTextMarkerAt(text[i:])
		if !found {
			out.WriteByte(text[i])
			i++

			continue
		}

		start := valueStart(text, i+len(marker.arg), marker)
		if start < 0 {
			// The flag is not followed by a value here, so it is left as it is.
			out.WriteByte(text[i])
			i++

			continue
		}

		out.WriteString(marker.stripped)
		end := strings.IndexAny(text[start:], marker.valueSeparators)
		if end < 0 {
			return out.String()
		}
		i = start + end
	}

	return out.String()
}

// inTextMarkerAt returns the marker the text starts with, if it starts with one.
func inTextMarkerAt(text string) (inTextMarker, bool) {
	for _, marker := range inTextMarkers {
		if strings.HasPrefix(text, marker.arg) {
			return marker, true
		}
	}

	return inTextMarker{}, false
}

// valueStart returns the index of the first byte of the value that follows the
// marker matched at the end of text[:at]. A flag that carries its value in the
// next word is followed by a run of whitespace, which belongs to the value and
// is skipped. It returns -1 when the text holds no value for the marker.
func valueStart(text string, at int, marker inTextMarker) int {
	if !marker.whitespaceSeparated {
		return at
	}
	if at == len(text) || !isValueSeparator(text[at], marker.valueSeparators) {
		return -1
	}
	for at < len(text) && isValueSeparator(text[at], marker.valueSeparators) {
		at++
	}

	return at
}

// isValueSeparator reports whether b ends a secret value for the separators.
func isValueSeparator(b byte, separators string) bool {
	return strings.IndexByte(separators, b) >= 0
}

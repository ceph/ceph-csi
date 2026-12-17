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

const (
	keyArg              = "--key="
	keyFileArg          = "--keyfile="
	secretArg           = "secret="
	optionsArgSeparator = ','
	strippedKey         = "--key=***stripped***"
	strippedKeyFile     = "--keyfile=***stripped***"
	strippedSecret      = "secret=***stripped***"
)

// InArgs strips values of either "--key"/"--keyfile" or "secret=".
// `args` is left unchanged.
// Expects only one occurrence of either "--key"/"--keyfile" or "secret=".
func InArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)

	if !stripKey(out) {
		stripSecret(out)
	}

	return out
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
}

var inTextMarkers = []inTextMarker{
	{arg: keyArg, stripped: strippedKey, valueSeparators: " \t\n\r"},
	{arg: keyFileArg, stripped: strippedKeyFile, valueSeparators: " \t\n\r"},
	{arg: secretArg, stripped: strippedSecret, valueSeparators: " \t\n\r,"},
}

// InText strips values of either "--key", "--keyfile" or "secret=" from free
// text. It is meant for output that repeats command line arguments, such as the
// stderr of a command that echoes its own arguments when it fails. Every
// occurrence is stripped, unlike InArgs, which expects a single one.
func InText(text string) string {
	var out strings.Builder

	rest := text
	for {
		idx, marker := nextInTextMarker(rest)
		if idx < 0 {
			out.WriteString(rest)

			break
		}

		out.WriteString(rest[:idx])
		out.WriteString(marker.stripped)
		rest = skipSecretValue(rest[idx+len(marker.arg):], marker)
	}

	return out.String()
}

// nextInTextMarker returns the position of the first secret carrying argument
// in text, and the marker that matched.
func nextInTextMarker(text string) (int, inTextMarker) {
	idx := -1
	var found inTextMarker

	for _, marker := range inTextMarkers {
		pos := strings.Index(text, marker.arg)
		if pos < 0 {
			continue
		}
		if idx < 0 || pos < idx {
			idx = pos
			found = marker
		}
	}

	return idx, found
}

// skipSecretValue drops the secret value at the start of rest, up to the
// separator that ends it, and returns what follows.
func skipSecretValue(rest string, marker inTextMarker) string {
	end := strings.IndexAny(rest, marker.valueSeparators)
	if end < 0 {
		return ""
	}

	return rest[end:]
}

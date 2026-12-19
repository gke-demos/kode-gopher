/*
Copyright 2026 Google LLC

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

package corpus

import "regexp"

// SecretRE matches credential-shaped text: an OAuth access token, a
// refresh token or private key in JSON (ADC files), a PEM private key.
// It also matches the JSON-escaped forms a transcript holds.
var SecretRE = regexp.MustCompile(`ya29\.[0-9A-Za-z_-]{20,}|\\?"refresh_token\\?"\s*:\s*\\?"[^"\\]{8,}|\\?"private_key\\?"\s*:\s*\\?"-----BEGIN|-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// HasSecret reports whether s holds credential-shaped text.
func HasSecret(s string) bool { return SecretRE.MatchString(s) }

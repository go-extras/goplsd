# Third-party notices

## Stokaro Ptah development configuration

The linter configuration and selected development/CI conventions are adapted
from [stokaro/ptah](https://github.com/stokaro/ptah) at commit
[`0b573d72b54cba9f6d11ab1a67c7202e602901a4`](https://github.com/stokaro/ptah/tree/0b573d72b54cba9f6d11ab1a67c7202e602901a4).
The adaptations, including omitted checks, are explained in the
[development guide](docs/development.md). The upstream license is reproduced
below. Original goplsd material remains covered by [LICENSE](LICENSE).

```text
MIT License

Copyright (c) 2026 Stokaro
Copyright (c) 2025, 2026 Denis Voytyuk

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## Research references and dependencies

The repository skills are an original synthesis of the sources registered in
[.agents/SOURCES.md](.agents/SOURCES.md), not redistributed copies of external
skill packages. Referencing a package does not import its license into this
repository. Preserve the original notices if substantial source material is
copied later.

Go dependencies retain their own licenses. An external gopls backend is not
relicensed by this project; the [fork and attribution policy](docs/upstream-evidence.md#fork-and-attribution-policy)
applies to copied or modified upstream implementation.

## Go tools private-backend patch

The checked-in [patch](patches/gopls-v0.24.0-private-mcp.patch) contains context
from `golang.org/x/tools/gopls` v0.24.0 at upstream commit
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`. The saved-file semantic index also
contains an adapted copy of that revision's
`gopls/internal/util/fingerprint` implementation in
[`internal/semanticindex/methodfingerprint`](internal/semanticindex/methodfingerprint).
It retains the upstream copyright header and provides serializable structural
method-signature identity and unification. Upstream code remains under the Go
Authors' BSD license reproduced below. The build retains that license as
`LICENSE.upstream` next to the private executable and provenance manifest.
The [hybrid MCP catalog](internal/service/hybrid_catalog.json) captures tool
descriptions and schemas returned by the qualified backend at the same
upstream revision. Those descriptors retain the Go Authors' BSD license.
Original private guard additions retain their MIT headers; the builder also
emits this repository's license as `LICENSE.goplsd`. Distributions of the private
backend must retain both notices.
The [patch ledger](docs/backend-patch.md) records the changes and removal policy.

```text
Copyright 2009 The Go Authors.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

## gopls core (golang.org/x/tools/gopls and golang.org/x/tools)

goplsd builds `golang.org/x/tools/gopls` and `golang.org/x/tools` from the
fork
[go-extras/golang-tools](https://github.com/go-extras/golang-tools): upstream
v0.24.0, revision
[`1f9922d1dcc5836d5c5bcb552c8fed230f885372`](https://github.com/golang/tools/tree/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls),
with the goplsd commits on branch `goplsd/v0.24.0`. The tags in use are the
replacements in [go.mod](go.mod). Upstream files remain under the license
below, which the fork's `LICENSE` and `gopls/LICENSE` reproduce. The goplsd commits are
original goplsd material covered by [LICENSE](LICENSE).

```text
Copyright 2009 The Go Authors.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

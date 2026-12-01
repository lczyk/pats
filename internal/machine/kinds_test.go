package machine

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"

	"github.com/lczyk/pats/src/sandbox/cache"
)

func builtinKind(t *testing.T, name string) *cache.Kind {
	t.Helper()
	spec := Defaults().Kind(name)
	require.That(t, spec != nil, "no builtin kind %s", name)
	k, err := spec.Compile()
	require.NoError(t, err)
	return k
}

// each builtin against urls of its ecosystem: the name, whether it is fixed,
// its digest and whether it is an index.
func TestBuiltinKinds(t *testing.T) {
	h64 := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		kind, url, accept string
		want              cache.Asked
	}{
		{"deb", "http://archive.ubuntu.com/ubuntu/pool/main/h/hello/hello_2.10-3_amd64.deb", "",
			cache.Asked{Covered: true, Name: "ubuntu pool/main/h/hello/hello_2.10-3_amd64.deb", Fixed: true}},
		{"deb", "http://ports.ubuntu.com/ubuntu-ports/pool/main/h/hello/hello_2.10-3_arm64.deb", "",
			cache.Asked{Covered: true, Name: "ubuntu-ports pool/main/h/hello/hello_2.10-3_arm64.deb", Fixed: true}},
		{"deb", "http://gb.archive.ubuntu.com/ubuntu/pool/main/h/hello/hello_2.10-3_amd64.deb", "",
			cache.Asked{Covered: true, Name: "ubuntu pool/main/h/hello/hello_2.10-3_amd64.deb", Fixed: true}},
		{"deb", "https://deb.debian.org/debian/pool/main/h/hello/hello_2.10-3_amd64.deb", "",
			cache.Asked{Covered: true, Name: "debian pool/main/h/hello/hello_2.10-3_amd64.deb", Fixed: true}},
		{"deb", "http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/by-hash/SHA256/" + h64, "",
			cache.Asked{Covered: true, Name: "by-hash " + h64, Fixed: true, Digest: "sha256:" + h64, Index: true}},
		{"deb", "http://archive.ubuntu.com/ubuntu/dists/noble/main/i18n/by-hash/SHA256/" + h64, "",
			cache.Asked{Covered: true, Name: "by-hash " + h64, Fixed: true, Digest: "sha256:" + h64}},
		{"deb", "http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.xz", "",
			cache.Asked{Covered: true, Name: "archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.xz", Index: true}},
		{"deb", "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease", "", cache.Asked{Covered: true}},
		{"deb", "http://archive.ubuntu.com/ubuntu/pool/main/h/hello.deb?x=1", "", cache.Asked{Covered: true}},
		{"deb", "http://example.com/ubuntu/pool/main/h/hello.deb", "", cache.Asked{}},

		{"pypi", "https://files.pythonhosted.org/packages/f9/9b/335f9764261e915ed497fcdeb11df5dfd6f7bf257d4a6a2a686d80da4d54/requests-2.32.3-py3-none-any.whl", "",
			cache.Asked{Covered: true, Name: "file /packages/f9/9b/335f9764261e915ed497fcdeb11df5dfd6f7bf257d4a6a2a686d80da4d54/requests-2.32.3-py3-none-any.whl",
				Fixed: true, Digest: "blake2b_256:f99b335f9764261e915ed497fcdeb11df5dfd6f7bf257d4a6a2a686d80da4d54"}},
		{"pypi", "https://files.pythonhosted.org/packages/f9/9b/335f9764261e915ed497fcdeb11df5dfd6f7bf257d4a6a2a686d80da4d54/requests-2.32.3-py3-none-any.whl.metadata", "",
			cache.Asked{Covered: true, Name: "file /packages/f9/9b/335f9764261e915ed497fcdeb11df5dfd6f7bf257d4a6a2a686d80da4d54/requests-2.32.3-py3-none-any.whl.metadata", Fixed: true}},
		{"pypi", "https://pypi.org/simple/requests/", "application/vnd.pypi.simple.v1+json",
			cache.Asked{Covered: true, Name: "pypi.org/simple/requests/ application/vnd.pypi.simple.v1+json"}},
		{"pypi", "https://pypi.org/pypi/requests/json", "", cache.Asked{}},

		{"npm", "https://registry.npmjs.org/chalk/-/chalk-5.3.0.tgz", "",
			cache.Asked{Covered: true, Name: "tarball /chalk/-/chalk-5.3.0.tgz", Fixed: true}},
		{"npm", "https://registry.npmjs.org/@types/node/-/node-22.0.0.tgz", "",
			cache.Asked{Covered: true, Name: "tarball /@types/node/-/node-22.0.0.tgz", Fixed: true}},
		{"npm", "https://registry.npmjs.org/chalk", "application/vnd.npm.install-v1+json",
			cache.Asked{Covered: true, Name: "/chalk application/vnd.npm.install-v1+json", Index: true}},

		{"crates", "https://static.crates.io/crates/serde/serde-1.0.200.crate", "",
			cache.Asked{Covered: true, Name: "crate serde 1.0.200", Fixed: true}},
		{"crates", "https://static.crates.io/crates/serde/1.0.200/download", "",
			cache.Asked{Covered: true, Name: "crate serde 1.0.200", Fixed: true}},
		{"crates", "https://static.crates.io/crates/serde-json/serde-json-1.0.0-rc.1.crate", "",
			cache.Asked{Covered: true, Name: "crate serde-json 1.0.0-rc.1", Fixed: true}},
		{"crates", "https://index.crates.io/se/rd/serde", "",
			cache.Asked{Covered: true, Name: "index.crates.io/se/rd/serde", Index: true}},
		{"crates", "https://index.crates.io/config.json", "",
			cache.Asked{Covered: true, Name: "index.crates.io/config.json"}},

		{"go", "https://proxy.golang.org/github.com/google/uuid/@v/v1.6.0.zip", "",
			cache.Asked{Covered: true, Name: "proxy.golang.org/github.com/google/uuid/@v/v1.6.0.zip", Fixed: true}},
		{"go", "https://proxy.golang.org/github.com/google/uuid/@v/v1.6.0.info", "", cache.Asked{Covered: true}},
		{"go", "https://proxy.golang.org/github.com/google/uuid/@v/list", "", cache.Asked{Covered: true}},
		{"go", "https://sum.golang.org/lookup/github.com/google/uuid@v1.6.0", "",
			cache.Asked{Covered: true, Name: "sum.golang.org/lookup/github.com/google/uuid@v1.6.0", Fixed: true}},
		{"go", "https://sum.golang.org/tile/8/0/x123/456.p/12", "", cache.Asked{Covered: true}},
		{"go", "https://sum.golang.org/latest", "", cache.Asked{}},

		{"github", "https://release-assets.githubusercontent.com/github-production-release-asset/1/abc?sig=x", "",
			cache.Asked{Covered: true, Name: "asset /github-production-release-asset/1/abc", Fixed: true}},
		{"github", "https://raw.githubusercontent.com/golang/go/" + strings.Repeat("a", 40) + "/LICENSE", "",
			cache.Asked{Covered: true, Name: "raw /golang/go/" + strings.Repeat("a", 40) + "/LICENSE", Fixed: true}},
		{"github", "https://raw.githubusercontent.com/golang/go/master/LICENSE", "", cache.Asked{Covered: true}},

		{"snap", "https://canonical-lgw01.cdn.snapcraftcontent.com/download-origin/canonical-lgw01/x_42.snap?token=t", "",
			cache.Asked{Covered: true, Name: "snap /download-origin/canonical-lgw01/x_42.snap", Fixed: true}},
	} {
		h := http.Header{}
		if tc.accept != "" {
			h.Set("Accept", tc.accept)
		}
		got, err := builtinKind(t, tc.kind).Ask(tc.url, h)
		require.NoError(t, err, tc.url)
		assert.Equal(t, got, tc.want, tc.url)
	}
}

// each index script against what its registry serves.
func TestBuiltinIndexes(t *testing.T) {
	h := func(c string) string { return strings.Repeat(c, 64) }
	for _, tc := range []struct {
		kind, url, body string
		want            map[string]string
	}{
		{"deb", "http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages",
			"Package: hello\nVersion: 2.10\nFilename: pool/main/h/hello.deb\nSize: 1\nSHA256: " + h("a") + "\n\n" +
				"Package: half\nFilename: pool/main/h/half.deb\n\n" +
				"Package: other\nSHA256: " + h("b") + "\nFilename: pool/main/o/other.deb\n",
			map[string]string{"ubuntu pool/main/h/hello.deb": "sha256:" + h("a"), "ubuntu pool/main/o/other.deb": "sha256:" + h("b")}},
		{"crates", "https://index.crates.io/se/rd/serde",
			`{"name":"serde","vers":"1.0.200","deps":[],"cksum":"` + h("c") + `","features":{},"yanked":false}` + "\n" +
				`{"name":"serde","vers":"1.0.201","cksum":"` + h("d") + `"}`,
			map[string]string{"crate serde 1.0.200": "sha256:" + h("c"), "crate serde 1.0.201": "sha256:" + h("d")}},
		{"npm", "https://registry.npmjs.org/chalk",
			`{"name":"chalk","versions":{"5.3.0":{"dist":{"tarball":"https://registry.npmjs.org/chalk/-/chalk-5.3.0.tgz","integrity":"sha512-` +
				strings.Repeat("A", 86) + `==","shasum":"` + strings.Repeat("e", 40) + `"}},"0.1.0":{"dist":{"tarball":"https://registry.npmjs.org/chalk/-/chalk-0.1.0.tgz","shasum":"` +
				strings.Repeat("f", 40) + `"}}}}`,
			map[string]string{"tarball /chalk/-/chalk-5.3.0.tgz": "sha512:" + strings.Repeat("0", 128),
				"tarball /chalk/-/chalk-0.1.0.tgz": "sha1:" + strings.Repeat("f", 40)}},
	} {
		got, failed, err := builtinKind(t, tc.kind).LearnIndex(strings.NewReader(tc.body), tc.url)
		require.NoError(t, err, tc.kind)
		assert.Equal(t, failed, 0, tc.kind)
		assert.EqualMaps(t, got, tc.want, tc.kind)
	}
}

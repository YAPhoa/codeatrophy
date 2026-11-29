package mcpserver_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"codeatrophy/internal/mcpserver"
	"codeatrophy/skills"
)

// connectSkills opens a session whose client can call the skills
// extension's methods.
func connectSkills(t *testing.T, f *fixture) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcp.ParamsBase, *mcpserver.SkillsListResult](c, "skills/list"); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*mcpserver.SkillsGetParams, *mcpserver.SkillsGetResult](c, "skills/get"); err != nil {
		t.Fatal(err)
	}
	s, err := c.Connect(f.ctx, &mcp.StreamableClientTransport{Endpoint: f.endpoint, HTTPClient: &http.Client{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSkillsExtension(t *testing.T) {
	f := newFixture(t, "")
	s := connectSkills(t, f)

	caps := s.InitializeResult().Capabilities
	if _, ok := caps.Extensions[mcpserver.SkillsExtension]; !ok || caps.Resources == nil || caps.Logging == nil {
		t.Fatalf("capabilities: %+v", caps)
	}

	list, err := mcp.CallCustomMethod[*mcp.ParamsBase, *mcpserver.SkillsListResult](f.ctx, s, "skills/list", &mcp.ParamsBase{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Skills) != 1 {
		t.Fatalf("skills/list: %+v", list.Skills)
	}
	sk := list.Skills[0]
	if sk.URI != "skill://codeatrophy/SKILL.md" || sk.Frontmatter["name"] != "codeatrophy" ||
		!strings.HasPrefix(sk.Frontmatter["description"], "Work on a Codeatrophy library") {
		t.Errorf("skill: %s %v", sk.URI, sk.Frontmatter)
	}

	// Every file of the folder is listed, and its digest and size are
	// those of the text resources/read returns.
	var want []string
	_ = fs.WalkDir(skills.FS, "codeatrophy", func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			want = append(want, "skill://"+p)
		}
		return err
	})
	if len(sk.Resources) != len(want) {
		t.Fatalf("resources: got %d, want %v", len(sk.Resources), want)
	}
	for i, r := range sk.Resources {
		if r.URI != want[i] {
			t.Errorf("resource %d: %s, want %s", i, r.URI, want[i])
		}
		res, err := s.ReadResource(f.ctx, &mcp.ReadResourceParams{URI: r.URI})
		if err != nil {
			t.Fatalf("read %s: %v", r.URI, err)
		}
		text := res.Contents[0].Text
		sum := sha256.Sum256([]byte(text))
		if r.Digest != "sha256:"+hex.EncodeToString(sum[:]) || r.Size != len(text) || res.Contents[0].MIMEType != "text/markdown" {
			t.Errorf("%s: digest %s size %d, read %d bytes of %s", r.URI, r.Digest, r.Size, len(text), res.Contents[0].MIMEType)
		}
	}

	got, err := mcp.CallCustomMethod[*mcpserver.SkillsGetParams, *mcpserver.SkillsGetResult](f.ctx, s, "skills/get", &mcpserver.SkillsGetParams{URI: sk.URI})
	if err != nil {
		t.Fatal(err)
	}
	if got.Skill.URI != sk.URI || len(got.Skill.Resources) != len(sk.Resources) || got.ResultType != "complete" {
		t.Errorf("skills/get: %+v", got)
	}

	_, err = mcp.CallCustomMethod[*mcpserver.SkillsGetParams, *mcpserver.SkillsGetResult](f.ctx, s, "skills/get", &mcpserver.SkillsGetParams{URI: "skill://other/SKILL.md"})
	var we *jsonrpc.Error
	if !errors.As(err, &we) || we.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("skills/get of an unknown skill: %v", err)
	}
}

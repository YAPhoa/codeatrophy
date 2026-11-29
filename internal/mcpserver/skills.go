package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"codeatrophy/skills"
)

// SkillsExtension is the identifier of the MCP skills extension
// (SEP-2640), under which the server serves the companion skill.
const SkillsExtension = "io.modelcontextprotocol/skills"

// A Skill is an entry of skills/list and skills/get: the URI of the
// skill's SKILL.md, its frontmatter, and every file of the skill.
type Skill struct {
	URI         string            `json:"uri"`
	Frontmatter map[string]string `json:"frontmatter"`
	Resources   []SkillResource   `json:"resources"`
}

// A SkillResource is one file of a skill, with the digest and size a
// client checks before loading it.
type SkillResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// SkillsListResult is the result of skills/list. Every skill fits on one
// page, so it never carries a cursor.
type SkillsListResult struct {
	mcp.ResultBase
	ResultType string  `json:"resultType"`
	Skills     []Skill `json:"skills"`
}

// SkillsGetParams are the parameters of skills/get.
type SkillsGetParams struct {
	mcp.ParamsBase
	URI string `json:"uri"`
}

// SkillsGetResult is the result of skills/get.
type SkillsGetResult struct {
	mcp.ResultBase
	ResultType string `json:"resultType"`
	Skill      Skill  `json:"skill"`
}

// skillsListParams are the parameters of skills/list. Its only one, the
// cursor, is ignored, since there is one page.
type skillsListParams struct {
	mcp.ParamsBase
}

// skillFile is a file of a skill as it is served.
type skillFile struct {
	uri  string
	text string
}

// companion is the embedded companion skill set. It is fixed at build
// time, so a mistake in it is a programming error caught by the tests.
var companion = mustLoadSkills(skills.FS)

type skillSet struct {
	skills []Skill
	files  []skillFile
}

func mustLoadSkills(fsys fs.FS) skillSet {
	set, err := loadSkills(fsys)
	if err != nil {
		panic(err)
	}
	return set
}

// loadSkills reads each folder at the root of fsys as a skill, whose
// SKILL.md frontmatter names it after its folder. Every file is Markdown,
// served as text.
func loadSkills(fsys fs.FS) (skillSet, error) {
	var set skillSet
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return set, err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		name := d.Name()
		sk := Skill{URI: "skill://" + name + "/SKILL.md"}
		err := fs.WalkDir(fsys, name, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			if path.Ext(p) != ".md" {
				return fmt.Errorf("skill %s: %s is not Markdown", name, p)
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			if !utf8.Valid(b) {
				return fmt.Errorf("skill %s: %s is not UTF-8", name, p)
			}
			sum := sha256.Sum256(b)
			uri := "skill://" + p
			sk.Resources = append(sk.Resources, SkillResource{URI: uri, Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: len(b)})
			set.files = append(set.files, skillFile{uri: uri, text: string(b)})
			if p == name+"/SKILL.md" {
				if sk.Frontmatter, err = frontmatter(string(b)); err != nil {
					return fmt.Errorf("skill %s: %w", name, err)
				}
			}
			return nil
		})
		if err != nil {
			return set, err
		}
		if sk.Frontmatter == nil {
			return set, fmt.Errorf("skill %s: no SKILL.md", name)
		}
		if sk.Frontmatter["name"] != name {
			return set, fmt.Errorf("skill %s: frontmatter names it %q", name, sk.Frontmatter["name"])
		}
		set.skills = append(set.skills, sk)
	}
	return set, nil
}

// frontmatter returns the fields of a SKILL.md's frontmatter. Only plain
// one-line "key: value" fields are read, which is all the skills here use;
// any other YAML is refused rather than misread.
func frontmatter(doc string) (map[string]string, error) {
	rest, ok := strings.CutPrefix(doc, "---\n")
	if !ok {
		return nil, fmt.Errorf("SKILL.md does not start with frontmatter")
	}
	block, _, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return nil, fmt.Errorf("SKILL.md frontmatter is not closed")
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(block, "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok || key == "" || strings.ContainsAny(key, " \t") || value == "" ||
			strings.ContainsAny(value[:1], `"'|>[{&*!%@#`) || strings.Contains(value, " #") {
			return nil, fmt.Errorf("frontmatter line %q is not a plain key: value", line)
		}
		fields[key] = value
	}
	return fields, nil
}

// registerSkills serves the companion skill: each file as a resource, and
// skills/list and skills/get, the methods of the skills extension.
func registerSkills(s *mcp.Server, set skillSet) {
	for _, f := range set.files {
		s.AddResource(&mcp.Resource{URI: f.uri, Name: strings.TrimPrefix(f.uri, "skill://"), MIMEType: "text/markdown"},
			func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: f.uri, MIMEType: "text/markdown", Text: f.text}}}, nil
			})
	}
	mustAdd(mcp.AddReceivingCustomMethod(s, "skills/list",
		func(context.Context, *mcp.ServerSession, *skillsListParams) (*SkillsListResult, error) {
			return &SkillsListResult{ResultType: "complete", Skills: set.skills}, nil
		}))
	mustAdd(mcp.AddReceivingCustomMethod(s, "skills/get",
		func(_ context.Context, _ *mcp.ServerSession, p *SkillsGetParams) (*SkillsGetResult, error) {
			for _, sk := range set.skills {
				if p != nil && sk.URI == p.URI {
					return &SkillsGetResult{ResultType: "complete", Skill: sk}, nil
				}
			}
			uri := ""
			if p != nil {
				uri = p.URI
			}
			data, _ := json.Marshal(map[string]string{"uri": uri})
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Skill not found", Data: data}
		}))
}

// mustAdd panics on an error registering a method, which only a name that
// shadows a standard MCP method causes.
func mustAdd(err error) {
	if err != nil {
		panic(err)
	}
}

package mcpserver

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadSkillsRefuses(t *testing.T) {
	skill := func(front string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("---\n" + front + "\n---\n\n# Body\n")}
	}
	cases := map[string]fstest.MapFS{
		"no SKILL.md":         {"a/notes.md": {Data: []byte("x")}},
		"name not the folder": {"a/SKILL.md": skill("name: b\ndescription: d")},
		"not Markdown":        {"a/SKILL.md": skill("name: a\ndescription: d"), "a/run.py": {Data: []byte("x")}},
		"quoted value":        {"a/SKILL.md": skill("name: a\ndescription: \"d\"")},
		"block value":         {"a/SKILL.md": skill("name: a\ndescription: >\n  d")},
		"comment":             {"a/SKILL.md": skill("name: a # the name\ndescription: d")},
		"no frontmatter":      {"a/SKILL.md": {Data: []byte("# Body\n")}},
	}
	for name, fsys := range cases {
		if _, err := loadSkills(fsys); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	set, err := loadSkills(fstest.MapFS{"a/SKILL.md": skill("name: a\ndescription: Does a: then b")})
	if err != nil || set.skills[0].Frontmatter["description"] != "Does a: then b" {
		t.Errorf("plain frontmatter: %v %+v", err, set)
	}
	if len(companion.skills) == 0 || !strings.HasPrefix(companion.skills[0].URI, "skill://") {
		t.Errorf("companion: %+v", companion.skills)
	}
}

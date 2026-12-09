// Package skills embeds the canonical isess agent skill document.
package skills

import _ "embed"

// Name is the directory/skill name installed into agent skill directories.
const Name = "isess"

// SkillMD is the embedded contents of skills/isess/SKILL.md.
//
//go:embed isess/SKILL.md
var SkillMD []byte

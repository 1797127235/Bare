package vfs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const searchManifestPrefix = "# bare:search:manifest "

// SearchEntry 是本地目录索引里的一条记录，对应一个可见的工具、资料或技能。
type SearchEntry struct {
	Kind string `json:"kind"` // 工具 | 资料 | 技能
	Path string `json:"path"` // 相对于 $BARE_ROOT 的路径
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

// SearchStub 生成 $BARE_ROOT/tools/search 可执行脚本。
// 索引清单直接作为注释行嵌在脚本末尾：
//   - 用 cat 或 --help 查看时直接读说明书，不会发任何请求；
//   - 运行时只读这份本地清单，毫秒级秒搜，绝不联网；
//   - 清单只包含当前策略允许可见的条目，不会泄露被禁止隐藏的工具。
func SearchStub(entries []SearchEntry, bin string) string {
	raw, _ := json.Marshal(entries)
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# tool: search\n")
	b.WriteString("# description: Search visible tools, resources, and skills locally without making network requests.\n")
	b.WriteString("# usage:\n")
	b.WriteString("#   tools/search <query>\n")
	b.WriteString("#   tools/search --tools <query>\n")
	b.WriteString("#   tools/search --resources --skills <query>\n")
	b.WriteString("exec " + shQuote(bin) + " __search --manifest \"$0\" -- \"$@\"\n")
	b.WriteString(searchManifestPrefix)
	b.Write(raw)
	b.WriteByte('\n')
	return b.String()
}

// ParseSearchManifest 从 tools/search 脚本文件中提取内嵌的本地索引清单。
func ParseSearchManifest(script []byte) ([]SearchEntry, error) {
	for _, line := range strings.Split(string(script), "\n") {
		if strings.HasPrefix(line, searchManifestPrefix) {
			payload := strings.TrimPrefix(line, searchManifestPrefix)
			var entries []SearchEntry
			if err := json.Unmarshal([]byte(payload), &entries); err != nil {
				return nil, fmt.Errorf("parse search manifest: %w", err)
			}
			return entries, nil
		}
	}
	return nil, fmt.Errorf("search manifest not found")
}

// SearchUsage 返回 tools/search --help 的使用说明。
const SearchUsage = `search — search visible tools, resources, and skills locally

usage:
  $BARE_ROOT/tools/search [--tools] [--resources] [--skills] <query>

flags:
  --tools       only search tools/
  --resources   only search resources/
  --skills      only search skills/
  -h, --help    show this help

Flags can be combined; with no scope flag, all three namespaces are searched.
Matches are case-insensitive substrings and print one path per line.
`

// RunSearch 解析参数并对本地索引执行大小写不敏感的子串检索，返回匹配的路径列表。
// 当 showHelp 为 true 时应打印 SearchUsage 并返回 0。
func RunSearch(entries []SearchEntry, args []string) (matches []string, showHelp bool, err error) {
	var wantTool, wantRes, wantSkill bool
	var terms []string
	endFlags := false
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags {
			switch a {
			case "-h", "--help":
				return nil, true, nil
			case "--tools":
				wantTool = true
				continue
			case "--resources":
				wantRes = true
				continue
			case "--skills":
				wantSkill = true
				continue
			}
			if strings.HasPrefix(a, "-") && a != "-" {
				return nil, false, fmt.Errorf("unknown flag %q (try --help)", a)
			}
		}
		terms = append(terms, a)
	}
	query := strings.ToLower(strings.TrimSpace(strings.Join(terms, " ")))
	if query == "" {
		return nil, false, fmt.Errorf("missing search query (try --help)")
	}
	// 不传任何范围开关时，默认搜索工具、资料、技能全部三类。
	if !wantTool && !wantRes && !wantSkill {
		wantTool, wantRes, wantSkill = true, true, true
	}

	for _, e := range entries {
		switch e.Kind {
		case "tool":
			if !wantTool {
				continue
			}
		case "resource":
			if !wantRes {
				continue
			}
		case "skill":
			if !wantSkill {
				continue
			}
		default:
			continue
		}
		hay := strings.ToLower(e.Path + "\n" + e.Name + "\n" + e.Desc)
		if strings.Contains(hay, query) {
			matches = append(matches, e.Path)
		}
	}
	return matches, false, nil
}

// readSkillSummary 读取 SKILL.md 的前 2 KiB 作为本地检索摘要，避免把超大文档全塞进索引。
func readSkillSummary(skillDir string) string {
	data, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		return ""
	}
	const maxSummary = 2048
	if len(data) > maxSummary {
		data = data[:maxSummary]
	}
	return strings.TrimSpace(string(data))
}

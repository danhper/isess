package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/pelletier/go-toml/v2"
)

// maxIncludeDepth bounds nested include chains.
const maxIncludeDepth = 8

// loadTree reads the TOML file at path and returns its contents merged on top
// of the files it includes (in order), the file's own include list, and every
// file read, includes first and path last.
func loadTree(path string, stack []string) (map[string]any, []string, []string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, p := range stack {
		if p == abs {
			return nil, nil, nil, fmt.Errorf("include cycle: %s is included again", abs)
		}
	}
	if len(stack) > maxIncludeDepth {
		return nil, nil, nil, fmt.Errorf("includes nested deeper than %d levels at %s", maxIncludeDepth, abs)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		if len(stack) > 0 {
			return nil, nil, nil, fmt.Errorf("reading included config %s (from %s): %w", abs, stack[len(stack)-1], err)
		}
		return nil, nil, nil, fmt.Errorf("reading config %s: %w", abs, err)
	}
	tree := map[string]any{}
	if err := toml.Unmarshal(data, &tree); err != nil {
		return nil, nil, nil, fmt.Errorf("parsing config %s: %w", abs, err)
	}
	includes, err := includeList(tree, abs)
	if err != nil {
		return nil, nil, nil, err
	}
	delete(tree, "include")

	merged := map[string]any{}
	var files []string
	for _, inc := range includes {
		sub, _, subFiles, err := loadTree(resolveInclude(inc, abs), append(stack, abs))
		if err != nil {
			return nil, nil, nil, err
		}
		mergeTables(merged, sub)
		files = append(files, subFiles...)
	}
	mergeTables(merged, tree)
	return merged, includes, append(files, abs), nil
}

// includeBase returns the merged contents of includes, resolved relative to the
// config file at path.
func includeBase(path string, includes []string) (map[string]any, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	base := map[string]any{}
	for _, inc := range includes {
		sub, _, _, err := loadTree(resolveInclude(inc, abs), []string{abs})
		if err != nil {
			return nil, err
		}
		mergeTables(base, sub)
	}
	return base, nil
}

func includeList(tree map[string]any, file string) ([]string, error) {
	raw, ok := tree["include"]
	if !ok {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("parsing config %s: include must be an array of paths", file)
	}
	out := make([]string, 0, len(items))
	for i, it := range items {
		s, ok := it.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("parsing config %s: include[%d] must be a non-empty path", file, i)
		}
		out = append(out, s)
	}
	return out, nil
}

// resolveInclude expands ~ and $HOME in inc and resolves relative paths against
// the directory of the including file.
func resolveInclude(inc, fromFile string) string {
	p := ExpandPath(inc)
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(fromFile), p)
	}
	return filepath.Clean(p)
}

// mergeTables overlays src onto dst: tables merge key by key, any other value
// (including arrays such as [[index.sources]]) replaces the one in dst.
func mergeTables(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeTables(dm, sm)
				continue
			}
			cp := map[string]any{}
			mergeTables(cp, sm)
			dst[k] = cp
			continue
		}
		dst[k] = v
	}
}

// pruneEqual returns the entries of full whose values differ from base,
// recursing into tables.
func pruneEqual(full, base map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range full {
		bv, ok := base[k]
		if !ok {
			out[k] = v
			continue
		}
		if fm, ok := v.(map[string]any); ok {
			if bm, ok := bv.(map[string]any); ok {
				if sub := pruneEqual(fm, bm); len(sub) > 0 {
					out[k] = sub
				}
				continue
			}
		}
		if !reflect.DeepEqual(v, bv) {
			out[k] = v
		}
	}
	return out
}

func toTable(v any) (map[string]any, error) {
	data, err := toml.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := toml.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// marshalWithIncludes renders cfg for a config file at path that includes
// other files: only values that differ from what the includes (and defaults)
// already give are written, so shared settings stay in the shared files.
func marshalWithIncludes(path string, cfg Config) ([]byte, error) {
	base, err := includeBase(path, cfg.Include)
	if err != nil {
		return nil, err
	}
	baseData, err := toml.Marshal(base)
	if err != nil {
		return nil, err
	}
	baseCfg := Default()
	if err := toml.Unmarshal(baseData, &baseCfg); err != nil {
		return nil, err
	}
	// Machine identity always stays in the local file; pin it so normalize
	// does not derive one for the shared base.
	baseCfg.MachineID, baseCfg.MachineName = cfg.MachineID, cfg.MachineName
	baseCfg.normalize()
	baseTable, err := toTable(baseCfg.forSave())
	if err != nil {
		return nil, err
	}
	full := cfg.forSave()
	full.Include = nil
	fullTable, err := toTable(full)
	if err != nil {
		return nil, err
	}
	out := pruneEqual(fullTable, baseTable)
	out["include"] = cfg.Include
	out["machine_id"] = cfg.MachineID
	out["machine_name"] = cfg.MachineName
	return toml.Marshal(out)
}

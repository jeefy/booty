package fleet

import (
	"encoding/base64"
	"fmt"
	"strings"
	"text/template/parse"
)

// Flight Control renders a fleet template's parameters per device, and
// 1.4.1 rejects a template whose parameters reference anything but
// .metadata.name and .metadata.labels.<key> (api/core/v1beta1/validation.go
// validateParametersInString). The checks below are that rule, applied to
// os.image and the config providers; Flight Control checks the
// applications itself.

// maxTemplateDepth is Flight Control's maxTemplateNestingDepth.
const maxTemplateDepth = 10

// templatedRefs are the config provider fields Flight Control renders, by
// provider key.
var templatedRefs = []struct {
	key    string
	fields []string
}{
	{"gitRef", []string{"targetRevision", "path"}},
	{"secretRef", []string{"name", "namespace", "mountPath"}},
	{"httpRef", []string{"filePath", "suffix"}},
}

// validateTemplateRefs checks the parameters of a device template spec.
func validateTemplateRefs(spec map[string]any) []error {
	var errs []error
	check := func(where string, v any) {
		s, _ := v.(string)
		if err := checkTemplateRefs(s); err != nil {
			errs = append(errs, fmt.Errorf("spec.template.spec.%s: %w", where, err))
		}
	}
	if os, ok := spec["os"].(map[string]any); ok {
		check("os.image", os["image"])
	}
	configs, _ := spec["config"].([]any)
	for i, c := range configs {
		cfg, _ := c.(map[string]any)
		for _, r := range templatedRefs {
			ref, _ := cfg[r.key].(map[string]any)
			for _, f := range r.fields {
				check(fmt.Sprintf("config[%d].%s.%s", i, r.key, f), ref[f])
			}
		}
		inline, _ := cfg["inline"].([]any)
		for j, x := range inline {
			file, _ := x.(map[string]any)
			check(fmt.Sprintf("config[%d].inline[%d].path", i, j), file["path"])
			content, _ := file["content"].(string)
			if enc, _ := file["contentEncoding"].(string); enc == "base64" {
				// Flight Control reports content that is not base64.
				b, err := base64.StdEncoding.DecodeString(content)
				if err != nil {
					continue
				}
				content = string(b)
			}
			check(fmt.Sprintf("config[%d].inline[%d].content", i, j), content)
		}
	}
	return errs
}

// checkTemplateRefs applies Flight Control's fleet template rule to s:
// only text, actions, if and with, and references to .metadata.name and
// .metadata.labels.<key>. Function names are Flight Control's to check.
func checkTemplateRefs(s string) error {
	if !strings.Contains(s, "{{") {
		return nil
	}
	t := parse.New("t")
	t.Mode = parse.SkipFuncCheck
	ts := map[string]*parse.Tree{}
	if _, err := t.Parse(s, "", "", ts); err != nil {
		return fmt.Errorf("invalid parameter syntax: %w", err)
	}
	root := t
	if d := ts["t"]; d != nil {
		root = d
	}
	return checkTemplateNodes(root.Root.Nodes, true, 0)
}

// checkTemplateNodes checks nodes; root says whether the dot is the device.
// Inside a with body it is not: $-rooted references are checked, and a
// dot-relative .metadata.* is rejected (use $.metadata).
func checkTemplateNodes(nodes []parse.Node, root bool, depth int) error {
	if depth > maxTemplateDepth {
		return fmt.Errorf("template exceeds maximum nesting depth of %d", maxTemplateDepth)
	}
	for _, node := range nodes {
		var err error
		switch n := node.(type) {
		case *parse.TextNode:
		case *parse.ActionNode:
			err = checkPipeRefs(n.Pipe, root)
		case *parse.IfNode:
			err = checkBranchRefs(&n.BranchNode, root, root, depth+1)
		case *parse.WithNode:
			err = checkBranchRefs(&n.BranchNode, false, root, depth+1)
		default:
			err = fmt.Errorf("template contains unsupported elements: %s", node)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkBranchRefs checks an if or with: its pipeline and else branch in the
// enclosing context, its body with bodyRoot.
func checkBranchRefs(b *parse.BranchNode, bodyRoot, root bool, depth int) error {
	if err := checkPipeRefs(b.Pipe, root); err != nil {
		return err
	}
	if b.List != nil {
		if err := checkTemplateNodes(b.List.Nodes, bodyRoot, depth); err != nil {
			return err
		}
	}
	if b.ElseList != nil {
		return checkTemplateNodes(b.ElseList.Nodes, root, depth)
	}
	return nil
}

func checkPipeRefs(pipe *parse.PipeNode, root bool) error {
	if pipe == nil {
		return nil
	}
	for _, cmd := range pipe.Cmds {
		for _, arg := range cmd.Args {
			var err error
			switch a := arg.(type) {
			case *parse.FieldNode:
				switch {
				case root:
					err = checkFieldPath(a.Ident)
				case len(a.Ident) > 0 && a.Ident[0] == "metadata":
					p := strings.Join(a.Ident, ".")
					err = fmt.Errorf("template references root field inside 'with' body: .%s (use $.%s to access root fields)", p, p)
				}
			case *parse.VariableNode:
				if len(a.Ident) > 1 && a.Ident[0] == "$" {
					err = checkFieldPath(a.Ident[1:])
				}
			case *parse.ChainNode:
				if len(a.Field) > 0 {
					err = fmt.Errorf("template contains unsupported chained field access: %s", a)
				}
			case *parse.PipeNode:
				err = checkPipeRefs(a, root)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// checkFieldPath allows .metadata.name, .metadata.labels and
// .metadata.labels.<key>.
func checkFieldPath(ident []string) error {
	if len(ident) == 0 {
		return nil
	}
	ok := len(ident) >= 2 && ident[0] == "metadata" &&
		(ident[1] == "name" && len(ident) == 2 || ident[1] == "labels" && len(ident) <= 3)
	if !ok {
		return fmt.Errorf("template references unsupported field: .%s", strings.Join(ident, "."))
	}
	return nil
}

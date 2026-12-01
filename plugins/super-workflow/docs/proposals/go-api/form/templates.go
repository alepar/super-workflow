package form

import (
	"errors"
	"strings"
)

const (
	templateSuffix = ".tmpl.md"
	templateRoot   = "{assets}/"
)

// TemplatePath is a root-relative prompt source name including its extension.
type TemplatePath struct{}

func (TemplatePath) Name() string { return "template-path" }

func (TemplatePath) Check(s string) error {
	stem, ok := strings.CutSuffix(s, templateSuffix)
	if !ok || stem == "" || strings.HasSuffix(stem, "/") || strings.ContainsAny(stem, "\\#{}") {
		return ErrTemplatePath
	}
	if err := (RepoPath{}).Check(s); err != nil {
		return errors.Join(ErrTemplatePath, err)
	}
	return nil
}

func (TemplatePath) Samples() []string { return []string{"task.tmpl.md", "shared/guide.tmpl.md"} }

// ErrTemplatePath identifies a malformed template source name.
var ErrTemplatePath = errors.New("expected a clean root-relative .tmpl.md path")

// TemplateAssetRef is the authored reference to a prompt source under
// the definition's effective assets root.
type TemplateAssetRef struct{}

func (TemplateAssetRef) Name() string { return "template-asset-ref" }

func (TemplateAssetRef) Check(s string) error {
	rel, ok := strings.CutPrefix(s, templateRoot)
	if !ok {
		return ErrTemplateAssetRef
	}
	return (TemplatePath{}).Check(rel)
}

func (TemplateAssetRef) Samples() []string {
	return []string{"{assets}/task.tmpl.md", "{assets}/shared/guide.tmpl.md"}
}

// ErrTemplateAssetRef identifies a missing asset root placeholder.
var ErrTemplateAssetRef = errors.New("expected a template path under {assets}/")

// TemplatePathOf returns the root-relative source path of ref.
func TemplatePathOf(ref Of[TemplateAssetRef]) Of[TemplatePath] {
	if ref.IsZero() {
		return Of[TemplatePath]{}
	}
	return Of[TemplatePath]{s: ref.s[len(templateRoot):]}
}

func init() {
	Register[TemplatePath]()
	Register[TemplateAssetRef]()
}

package parser

import (
	"bytes"
	"path"
	"regexp"
	"strings"

	BazelLog "github.com/aspect-build/aspect-gazelle/common/logger"
	"github.com/aspect-build/aspect-gazelle/common/treesitter/grammars/tsx"
	"github.com/aspect-build/aspect-gazelle/common/treesitter/grammars/typescript"

	treeutils "github.com/aspect-build/aspect-gazelle/common/treesitter"
)

// Parse and find imports using TreeSitter (https://tree-sitter.github.io/).
// ESM imports which are always at the root of the AST can be easily found.
// CommonJS and dynamic imports can be anywhere within the AST and are found using
// TreeSitter AST queries.

// TreeSitter playground: https://tree-sitter.github.io/tree-sitter/playground

type ParseResult struct {
	// Imports interpreted based on the format such as distinguishing relative vs absolute imports
	Imports []string

	// Imports sourced from jsx/tsx attributes
	JSXImports []string

	// Imports known to always be relative to the file no matter what format they are in
	URLImports []string

	// Defined module names via "declare module 'modname' { ... }"
	Modules []string
}

type ParseErrors struct {
	Errors []error
}

var _ error = (*ParseErrors)(nil)

func (pe *ParseErrors) Error() string {
	s := make([]string, 0, len(pe.Errors))
	for _, err := range pe.Errors {
		s = append(s, err.Error())
	}
	return strings.Join(s, "\n")
}

// A query finding dependencies and declarations in TypeScript/JavaScript files.
//
// Query matches may include captures:
// - from: a string representing an imported resource such as a name or path
// - triple-slash: a triple-slash directive comment
// - defined: a string representing a defined module name
const importsQuery = `
	(call_expression
		function: [
			(identifier) @equals-require
			(import)
		]
		arguments: (arguments . (comment)* . (string (string_fragment) @from))

		(#eq? @equals-require "require")
	)

	(program
		(import_statement
			source: (string (string_fragment) @from)
		)
	)

	(program
		(export_statement
			source: (string (string_fragment) @from)
		)
	)

	(program
		(comment) @triple-slash
		(#match? @triple-slash "^///\\s*<reference\\s+(?:path|types)\\s*=")
	)

	(program
		(ambient_declaration
			(module
				body: (statement_block [
					(import_statement
						source: (string (string_fragment) @from)
					)
					(export_statement
						source: (string (string_fragment) @from)
					)
				])
			)
		)
	)

	(program
		(ambient_declaration
			(module
				name: (string (string_fragment) @defined)
			)
		)
	)

	(new_expression
		constructor: (identifier) @equals-url
		arguments: (arguments
			. (string (string_fragment) @url-from)
			. (member_expression
				object: (meta_property)
				property: (property_identifier) @meta-url
			)
		)

		(#eq? @equals-url "URL")
		(#eq? @meta-url "url")
	)
`

// Additional queries for Jsx/Tsx files to capture assets in jsx elements.
const importsQueryJsx = importsQuery + `
	(jsx_opening_element name: (identifier) @jsx-tag
		(jsx_attribute
			(property_identifier) @jsx-attr
			(string (string_fragment) @jsx-from)
			(#match? @jsx-attr "^(src|poster)$")
		)
		(#match? @jsx-tag "^(img|video|source|audio|track)$")
	)

	(jsx_self_closing_element name: (identifier) @jsx-tag
		(jsx_attribute
			(property_identifier) @jsx-attr
			(string (string_fragment) @jsx-from)
			(#match? @jsx-attr "^(src|poster)$")
		)
		(#match? @jsx-tag "^(img|video|source|audio|track)$")
	)
`

// Note that we intentionally omit "lib" here since these directives do not result in a separate dependency
// See: https://www.typescriptlang.org/docs/handbook/triple-slash-directives.html#-reference-lib-
// > This directive allows a file to explicitly include an existing built-in lib file
var tripleSlashRe = regexp.MustCompile(`^///\s*<reference\s+(?:path|types)\s*=\s*"(?P<lib>[^"]+)"`)

func ParseSource(filePath string, sourceCode []byte) (ParseResult, error) {
	if isVueFilename(filePath) {
		return parseVueSource(filePath, sourceCode)
	}

	var imports []string
	var jsxImports []string
	var urlImports []string
	var modules []string
	var errs []error

	lang := filenameToLanguage(filePath)

	BazelLog.Debugf("Parsing JS source: %s (%v)", filePath, lang)

	// Parse the source code
	tree, err := treeutils.ParseSourceCode(lang, filePath, sourceCode)
	if err != nil {
		errs = append(errs, err)
	}

	if tree != nil {
		defer tree.Close()

		querySource := importsQuery
		if isTsxFilename(filePath) {
			querySource = importsQueryJsx
		}

		// Query for more complex non-root node imports.
		q, err := treeutils.GetQuery(lang, querySource)
		if err != nil {
			BazelLog.Fatalf("Failed to create js 'importsQuery': %v", err)
		}
		for queryResult := range tree.Query(q) {
			BazelLog.Tracef("AST Query %q: %v", filePath, queryResult)

			caps := queryResult.Captures()
			if from, isFrom := caps["from"]; isFrom {
				imports = append(imports, from)
			} else if from, isFrom := caps["jsx-from"]; isFrom {
				jsxImports = append(jsxImports, from)
			} else if from, isFrom := caps["url-from"]; isFrom {
				urlImports = append(urlImports, from)
			} else if tripSlash, isTripSlash := caps["triple-slash"]; isTripSlash {
				// Parse triple-slash directives
				if lib, ok := getTripleSlashDirectiveModule(tripSlash); ok {
					imports = append(imports, lib)
				}
			} else if defined, isDefined := caps["defined"]; isDefined {
				modules = append(modules, defined)
			} else {
				BazelLog.Fatalf("Unexpected query result for %q: %v", filePath, queryResult)
			}
		}

		// Parse errors. Only log them due to many false positives potentially caused by issues
		// such as only parsing a single file at a time so type information from other files is missing.
		if BazelLog.IsTraceEnabled() {
			treeErrors := tree.QueryErrors()
			if treeErrors != nil {
				BazelLog.Tracef("TreeSitter query errors: %v", treeErrors)
			}
		}
	}

	result := ParseResult{
		Imports:    imports,
		JSXImports: jsxImports,
		URLImports: urlImports,
		Modules:    modules,
	}

	var perr error
	if len(errs) > 0 {
		perr = &ParseErrors{errs}
	}

	return result, perr
}

// Extract the module name out of a triple-slash directive comment.
//
// See: https://www.typescriptlang.org/docs/handbook/triple-slash-directives.html
func getTripleSlashDirectiveModule(comment string) (string, bool) {
	submatches := tripleSlashRe.FindAllStringSubmatchIndex(comment, -1)
	if len(submatches) != 1 {
		return "", false
	}

	lib := tripleSlashRe.ExpandString(make([]byte, 0), "$lib", comment, submatches[0])
	return string(lib), len(lib) > 0
}

func isTsxFilename(filename string) bool {
	ext := path.Ext(filename)
	return ext == ".tsx" || ext == ".jsx"
}

func isVueFilename(filename string) bool {
	return path.Ext(filename) == ".vue"
}

// File extension to language
func filenameToLanguage(filename string) treeutils.Language {
	if isTsxFilename(filename) {
		return tsx.NewLanguage()
	}

	return typescript.NewLanguage()
}

var vueScriptOpenTag = regexp.MustCompile(`(?i)<script[^>]*>`)
var vueScriptCloseTag = []byte("</script>")

// extractVueScriptBlock extracts the content of the first <script> block in a
// Vue SFC. Returns nil if no script block is found.
func extractVueScriptBlock(source []byte) []byte {
	loc := vueScriptOpenTag.FindIndex(source)
	if loc == nil {
		return nil
	}
	start := loc[1]
	end := bytes.Index(source[start:], vueScriptCloseTag)
	if end == -1 {
		return nil
	}
	return source[start : start+end]
}

// isVueScriptTs returns true if the <script> tag has a lang="ts" attribute.
func isVueScriptTs(source []byte) bool {
	loc := vueScriptOpenTag.FindIndex(source)
	if loc == nil {
		return false
	}
	tag := source[loc[0]:loc[1]]
	return bytes.Contains(tag, []byte(`lang="ts"`)) || bytes.Contains(tag, []byte(`lang='ts'`))
}

func parseVueSource(filePath string, sourceCode []byte) (ParseResult, error) {
	scriptBlock := extractVueScriptBlock(sourceCode)
	if scriptBlock == nil {
		return ParseResult{}, nil
	}

	// Use TypeScript parser — it handles both JS and TS content.
	lang := typescript.NewLanguage()
	if isVueScriptTs(sourceCode) {
		// TS and JS both parse fine with the typescript grammar, but if we ever
		// need TSX support in Vue we'd switch here.
		lang = typescript.NewLanguage()
	}

	BazelLog.Debugf("Parsing Vue SFC script block: %s", filePath)

	tree, err := treeutils.ParseSourceCode(lang, filePath, scriptBlock)
	if err != nil {
		return ParseResult{}, &ParseErrors{[]error{err}}
	}
	if tree == nil {
		return ParseResult{}, nil
	}
	defer tree.Close()

	var imports []string
	var urlImports []string
	var modules []string

	q, err := treeutils.GetQuery(lang, importsQuery)
	if err != nil {
		BazelLog.Fatalf("Failed to create js 'importsQuery' for Vue SFC: %v", err)
	}
	for queryResult := range tree.Query(q) {
		caps := queryResult.Captures()
		if from, isFrom := caps["from"]; isFrom {
			imports = append(imports, from)
		} else if from, isFrom := caps["url-from"]; isFrom {
			urlImports = append(urlImports, from)
		} else if tripSlash, isTripSlash := caps["triple-slash"]; isTripSlash {
			if lib, ok := getTripleSlashDirectiveModule(tripSlash); ok {
				imports = append(imports, lib)
			}
		} else if defined, isDefined := caps["defined"]; isDefined {
			modules = append(modules, defined)
		}
	}

	return ParseResult{
		Imports:    imports,
		URLImports: urlImports,
		Modules:    modules,
	}, nil
}

package main

import (
	_ "embed"
	"html/template"
)

//go:embed management_page.html
var statusTemplateSource string

var statusTemplate = template.Must(template.New("recovery-status").Parse(statusTemplateSource))

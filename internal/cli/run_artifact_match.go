package cli

import "regexp"

func CompileRunArtifactGlob(glob string) (*regexp.Regexp, error) {
	return regexp.Compile("(?s)" + artifactGlobRegex(glob))
}

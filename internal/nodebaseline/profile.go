package nodebaseline

import _ "embed"

//go:embed profile.json
var profileData []byte

func Profile() []byte { return append([]byte(nil), profileData...) }

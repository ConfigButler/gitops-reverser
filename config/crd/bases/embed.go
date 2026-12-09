// SPDX-License-Identifier: Apache-2.0

// Package bases embeds the CRDs controller-gen generates into this folder, for the tools that check a
// configuration against the schema the API server enforces (manifest-analyzer --mode check). Only
// the YAML files are the CRDs; this file is not one, and the tasks that copy or prune the folder
// match *.yaml.
package bases

import "embed"

// CRDs holds the generated CustomResourceDefinitions of the configbutler.ai API.
//
//go:embed configbutler.ai_*.yaml
var CRDs embed.FS

// Command authority-export writes the authority.json the node exports: the
// Go field names that metis_getReplayConfig serves.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"os"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

func main() {
	in := flag.String("in", "spec/genesis/authority.json", "trusted network authority")
	out := flag.String("out", "spec/genesis/authority.export.json", "exported authority")
	flag.Parse()

	auth, err := jsonfile.Read[l1source.Authority](*in)
	if err != nil {
		log.Fatal(err)
	}
	raw, err := json.Marshal(auth)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, raw, 0600); err != nil {
		log.Fatal(err)
	}
}

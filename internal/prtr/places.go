package prtr

import (
	"fmt"
	"strings"
)

// place is a province or region as spelled in the register, plus extra accepted names.
type place struct {
	name    string
	aliases string // separated by '/'
}

// provinces lists all 52 province names exactly as MITECO writes them.
var provinces = []place{
	{"Alava", "Araba"}, {"Albacete", ""}, {"Alicante/Alacant", ""}, {"Almería", ""},
	{"Asturias", ""}, {"Ávila", ""}, {"Badajoz", ""}, {"Balears (Illes)", "Balears/Baleares/Islas Baleares"},
	{"Barcelona", ""}, {"Burgos", ""}, {"Cáceres", ""}, {"Cádiz", ""}, {"Cantabria", ""},
	{"Castellón/Castelló", ""}, {"Ceuta", ""}, {"Ciudad Real", ""}, {"Córdoba", ""},
	{"Coruña (A)", "Coruña/La Coruña"}, {"Cuenca", ""}, {"Girona", "Gerona"}, {"Granada", ""},
	{"Guadalajara", ""}, {"Guipúzcoa", "Gipuzkoa"}, {"Huelva", ""}, {"Huesca", ""}, {"Jaén", ""},
	{"León", ""}, {"Lleida", "Lérida"}, {"Lugo", ""}, {"Madrid", ""}, {"Málaga", ""}, {"Melilla", ""},
	{"Murcia", ""}, {"Navarra", "Nafarroa"}, {"Ourense", "Orense"}, {"Palencia", ""},
	{"Palmas (Las)", "Palmas"}, {"Pontevedra", ""}, {"Rioja (La)", "Rioja"}, {"Salamanca", ""},
	{"Santa Cruz de Tenerife", "Tenerife"}, {"Segovia", ""}, {"Sevilla", ""}, {"Soria", ""},
	{"Tarragona", ""}, {"Teruel", ""}, {"Toledo", ""}, {"Valencia/València", ""}, {"Valladolid", ""},
	{"Vizcaya", "Bizkaia"}, {"Zamora", ""}, {"Zaragoza", ""},
}

// regions lists the autonomous communities and cities exactly as MITECO writes them.
var regions = []place{
	{"Andalucía", ""}, {"Aragón", ""}, {"Asturias (Principado de)", "Asturias"},
	{"Balears (Illes)", "Balears/Baleares/Islas Baleares"}, {"Canarias", "Islas Canarias"},
	{"Cantabria", ""}, {"Castilla y León", ""}, {"Castilla-La Mancha", ""}, {"Cataluña", "Catalunya"},
	{"Ciudad Autónoma de Ceuta", "Ceuta"}, {"Ciudad Autónoma de Melilla", "Melilla"},
	{"Comunidad Valenciana", "Comunitat Valenciana/Valencia"}, {"Extremadura", ""}, {"Galicia", ""},
	{"Madrid (Comunidad de)", "Madrid"}, {"Murcia (Región de)", "Murcia"},
	{"Navarra (Comunidad Foral de)", "Navarra"}, {"País Vasco", "Euskadi"}, {"Rioja (La)", "Rioja"},
}

var (
	provinceIndex = indexPlaces(provinces)
	regionIndex   = indexPlaces(regions)
)

// indexPlaces maps every accepted folded spelling to the published name: the name itself,
// each half of a bilingual name, "Coruña (A)" in natural order, and the aliases.
func indexPlaces(places []place) map[string]string {
	index := make(map[string]string)
	for _, p := range places {
		index[FoldSearch(p.name)] = p.name
		for _, part := range strings.Split(p.name+"/"+p.aliases, "/") {
			if head, article, ok := strings.Cut(part, " ("); ok {
				part = strings.TrimSuffix(article, ")") + " " + head
			}
			if key := FoldSearch(part); key != "" {
				index[key] = p.name
			}
		}
	}
	return index
}

func resolvePlace(kind string, index map[string]string, places []place, text string) (string, error) {
	if name, ok := index[FoldSearch(text)]; ok {
		return name, nil
	}
	if name, ok := resolveBilingual(index, text); ok {
		return name, nil
	}
	names := make([]string, len(places))
	for i, p := range places {
		names[i] = p.name
	}
	return "", &ValidationError{Message: fmt.Sprintf("unknown %s %q; expected one of: %s", kind, clip(text), strings.Join(names, ", "))}
}

// resolveBilingual accepts a name written in two languages, such as "Araba/Álava", when
// every part names the same place.
func resolveBilingual(index map[string]string, text string) (string, bool) {
	parts := strings.Split(text, "/")
	name := index[FoldSearch(parts[0])]
	for _, part := range parts[1:] {
		if index[FoldSearch(part)] != name {
			return "", false
		}
	}
	return name, name != ""
}

// samePlace compares a published name with a resolved one, tolerating future respelling.
func samePlace(index map[string]string, published, want string) bool {
	return published == want || index[FoldSearch(published)] == want
}

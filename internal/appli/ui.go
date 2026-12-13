package appli

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
)

// interfaceStatique sert le build de l'interface (dossier configure). Un dossier
// n'est jamais liste. Un fichier absent reste un 404 s'il est a la racine (favicon.ico)
// ou sous un dossier du build (assets/...) ; tout autre chemin est une route du client
// et retombe sur index.html, meme avec un point : les identifiants en portent
// (/lecture/series:iptva:1420095.mkv, 13/12 : 404 a chaque rafraichissement).
//
// En-tetes : CSP restrictive (aucun script ou style tiers ; les images viennent
// toutes de ce service, qui relaie les logos du fournisseur par /api/v1/image/<jeton> :
// aucun hote tiers, donc aucune adresse de fournisseur ne fuit ; les medias sont lus
// depuis ce service), jamais
// d'incrustation dans un cadre.
func interfaceStatique(dossier string, hsts bool) http.Handler {
	racine := os.DirFS(dossier)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src 'self' blob:; "+
			"style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "methode non permise", http.StatusMethodNotAllowed)
			return
		}
		p := path.Clean("/" + req.URL.Path)
		if strings.HasSuffix(req.URL.Path, "/") {
			p = path.Join(p, "index.html")
		}
		info, err := fs.Stat(racine, strings.TrimPrefix(p, "/"))
		switch {
		case err == nil && !info.IsDir():
			// fichier existant
		case path.Ext(p) == "" || !fichierDuBuild(racine, p):
			p = "/index.html" // route du client
		default:
			http.NotFound(w, req)
			return
		}
		if p == "/index.html" {
			h.Set("Cache-Control", "no-cache")
		}
		// ServeContent plutot que FileServer : ce dernier redirige /index.html vers « ./ »
		// (boucle avec notre repli) et expose les listes de dossier.
		f, err := racine.Open(strings.TrimPrefix(p, "/"))
		if err != nil {
			http.NotFound(w, req)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		rs, ok := f.(io.ReadSeeker)
		if err != nil || st.IsDir() || !ok {
			http.NotFound(w, req)
			return
		}
		http.ServeContent(w, req, path.Base(p), st.ModTime(), rs)
	})
}

// fichierDuBuild : le chemin designe-t-il un fichier du build (racine, ou sous l'un de ses
// dossiers) plutot qu'une route du client ?
func fichierDuBuild(racine fs.FS, p string) bool {
	premier, reste, sousDossier := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	if !sousDossier || reste == "" {
		return true
	}
	info, err := fs.Stat(racine, premier)
	return err == nil && info.IsDir()
}

package api

// Diffusion vers un televiseur (US-40) : le lecteur demande un LIEN SIGNE a duree
// limitee, que l'appareil de diffusion (Chromecast, televiseur) va chercher SANS cookie.
//
// Le jeton est scelle par hls.Sceau (chiffre et authentifie, domaine « cast » : un jeton
// de segment ou d'image n'ouvre jamais ce domaine) et porte seulement l'identifiant de
// SESSION, la ressource autorisee (une chaine ou un contenu) et la date d'expiration :
// jamais de secret ni d'adresse du fournisseur. A chaque requete, la session doit encore
// exister (revocation = 401) ; la requete est ensuite servie par les gestionnaires
// existants COMME SI elle venait de cette session (meme bail, meme place chez le
// fournisseur), et les playlists emettent leurs segments sous le meme prefixe signe.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mytv/internal/domain"
	"mytv/internal/hls"
	"mytv/internal/live"
	"mytv/internal/vod"
)

const (
	// Libelles de derivation du domaine « cast » : distincts de ceux des segments, des
	// images et de la conversion.
	libelleCastChiffrement = "mytv/cast/jeton/chiffrement/v1"
	libelleCastNonce       = "mytv/cast/jeton/nonce/v1"
	porteeCast             = "cast"
	castDureeParDefaut     = 12 * time.Hour
	// parametresMax borne la chaine de parametres recopiee dans le lien.
	parametresMax = 256
)

var (
	// reParametresCast : la chaine de parametres telle que recopiee (« cap=hevc,eac3&qualite=auto »).
	reParametresCast = regexp.MustCompile(`^[A-Za-z0-9_.,:=&-]*$`)
	// clesParametresCast : les seuls parametres de lecture qu'un lien peut porter.
	clesParametresCast = map[string]bool{"cap": true, "qualite": true, "forcer": true, "t": true, "client": true}
	// reCapacitesTS : ce que la requete du televiseur peut demander au flux continu (?cap=).
	reCapacitesTS = regexp.MustCompile(`^[A-Za-z0-9,]{1,64}$`)
	errJetonCast  = errors.New("api : jeton de diffusion invalide")
)

// chargeCast est ce que porte un jeton de diffusion.
type chargeCast struct {
	session   string
	ressource string // « live:<chaine> » ou « vod:<id> »
	expire    time.Time
}

func (c chargeCast) encoder() string {
	return c.session + "\x00" + c.ressource + "\x00" + strconv.FormatInt(c.expire.Unix(), 10)
}

func decoderChargeCast(s string) (chargeCast, error) {
	m := strings.Split(s, "\x00")
	if len(m) != 3 || m[0] == "" || m[1] == "" {
		return chargeCast{}, errJetonCast
	}
	ts, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return chargeCast{}, errJetonCast
	}
	return chargeCast{session: m[0], ressource: m[1], expire: time.Unix(ts, 0).UTC()}, nil
}

func (a *API) declarerCast() {
	a.route("POST", "/cast/lien", Session, a.lienCast)
	// Niveau Lecture SANS cookie : le jeton du chemin designe la session. Enregistree sans
	// methode pour repondre 405 (et non 404) aux ecritures ; GET et HEAD seulement.
	a.routes = append(a.routes, Route{"GET", "/cast/{jeton}/{chemin}", Lecture})
	a.mux.HandleFunc(Prefixe+"/cast/{jeton}/{chemin...}", a.servirCast)
}

func (a *API) castDuree() time.Duration {
	if a.opt.CastDuree > 0 {
		return a.opt.CastDuree
	}
	return castDureeParDefaut
}

// Genres de lien (etiquette « type » de cast_liens_total).
const (
	genreLive     = "live"      // playlist HLS du direct (Cast, AirPlay)
	genreLiveTS   = "live_ts"   // direct en MPEG-TS continu (televiseur DLNA, US-48)
	genreVod      = "vod"       // contenu, lecture habituelle ou HLS
	genreVodNatif = "vod_natif" // contenu relaye tel quel (client=natif, televiseur DLNA, US-48)
)

// Types MIME annonces dans la reponse de /cast/lien (champ `type`, US-48 CA3).
const typeHLS = "application/x-mpegURL"

// cibleCast : ce que designe le champ `lecture` d'une demande de lien.
type cibleCast struct {
	ressource string // « live:<chaine> » ou « vod:<id> » : ce que porte le jeton
	chemin    string // chemin relatif sous le prefixe signe
	genre     string
	hls       bool // le lien mene a une playlist (.m3u8)
}

// ressourceCast traduit le champ `lecture` d'une demande de lien en ressource du jeton et en
// chemin relatif sous le prefixe signe. Rien d'autre qu'une chaine ou un contenu du schema.
func ressourceCast(lecture string) (cibleCast, bool) {
	if fichier, ok := strings.CutPrefix(lecture, Prefixe+"/live/"); ok {
		if chaine, ok := strings.CutSuffix(fichier, ".m3u8"); ok && reChaine.MatchString(chaine) {
			return cibleCast{"live:" + chaine, "live/" + chaine + ".m3u8", genreLive, true}, true
		}
		// Televiseur DLNA (US-48) : le direct en MPEG-TS continu, meme jeton, meme ressource.
		if chaine, ok := strings.CutSuffix(fichier, ".ts"); ok && reChaine.MatchString(chaine) {
			return cibleCast{"live:" + chaine, "live/" + chaine + ".ts", genreLiveTS, false}, true
		}
		return cibleCast{}, false
	}
	if id, ok := strings.CutPrefix(lecture, Prefixe+"/vod/"); ok {
		if reContenuID.MatchString(id) {
			return cibleCast{"vod:" + id, "vod/" + id, genreVod, false}, true
		}
		// Lecture HLS (Safari, AirPlay) : le lien mene a la playlist, ses segments suivent.
		if id, ok := strings.CutSuffix(id, "/hls/index.m3u8"); ok && reContenuID.MatchString(id) {
			return cibleCast{"vod:" + id, "vod/" + id + "/hls/index.m3u8", genreVod, true}, true
		}
	}
	return cibleCast{}, false
}

// cheminTS rend la chaine d'un chemin signe « live/<chaine>.ts » (direct continu).
func cheminTS(chemin string) (string, bool) {
	reste, ok := strings.CutPrefix(chemin, "live/")
	if !ok {
		return "", false
	}
	chaine, ok := strings.CutSuffix(reste, ".ts")
	return chaine, ok && reChaine.MatchString(chaine)
}

// ressourceDuChemin rend la ressource que designe le reste du chemin d'une requete signee :
// la chaine pour sa playlist et ses segments (sous-playlists, cles et segments de conversion
// compris : tous sont emis sous /live/<chaine>/seg/), l'identifiant pour un contenu.
func ressourceDuChemin(chemin string) (string, bool) {
	if reste, ok := strings.CutPrefix(chemin, "live/"); ok {
		if chaine, ok := strings.CutSuffix(reste, ".m3u8"); ok && reChaine.MatchString(chaine) {
			return "live:" + chaine, true
		}
		if chaine, ok := cheminTS(chemin); ok {
			return "live:" + chaine, true
		}
		chaine, seg, ok := strings.Cut(reste, "/seg/")
		if ok && reChaine.MatchString(chaine) && seg != "" && !strings.Contains(seg, "/") {
			return "live:" + chaine, true
		}
		return "", false
	}
	if reste, ok := strings.CutPrefix(chemin, "vod/"); ok {
		id, fichier, hls := strings.Cut(reste, "/hls/")
		if reContenuID.MatchString(id) && (!hls || reFichierHLS.MatchString(fichier)) {
			return "vod:" + id, true
		}
	}
	return "", false
}

// reFichierHLS : les fichiers d'une lecture HLS de film (vod.ServirHLS les verifie aussi).
var reFichierHLS = regexp.MustCompile(`^(index\.m3u8|init\.mp4|seg[0-9]{5}\.(m4s|ts))$`)

// validerParametresCast : la chaine est recopiee TELLE QUELLE dans le lien, apres controle
// (parametres de lecture connus, valeurs sans caractere de structure d'URL).
func validerParametresCast(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > parametresMax || !reParametresCast.MatchString(p) {
		return false
	}
	valeurs, err := url.ParseQuery(p)
	if err != nil {
		return false
	}
	for cle, v := range valeurs {
		if !clesParametresCast[cle] {
			return false
		}
		// client : seul « natif » existe (fichier relaye tel quel, US-48).
		if cle == "client" && (len(v) != 1 || v[0] != vod.ClientNatif) {
			return false
		}
	}
	return true
}

// sansClient retire `client=` d'une chaine de parametres deja validee, le reste tel quel : il
// n'a de sens que pour un contenu relaye tel quel (ignore pour le direct et le HLS).
func sansClient(p string) string {
	var garde []string
	for _, m := range strings.Split(p, "&") {
		if m != "" && !strings.HasPrefix(m, "client=") && m != "client" {
			garde = append(garde, m)
		}
	}
	return strings.Join(garde, "&")
}

// demandeNatif : la requete (ou la chaine de parametres) demande le client natif.
func demandeNatif(q url.Values) bool { return q.Get("client") == vod.ClientNatif }

// demandeDecalee : `t=` demande une position > 0 (flux fabrique, sans plage d'octets).
func demandeDecalee(q url.Values) bool {
	t, err := strconv.ParseFloat(q.Get("t"), 64)
	return err == nil && t > 0
}

// typeLien : le type MIME de ce que servira le lien (champ `type`), vide s'il n'est pas connu
// d'avance (lecture habituelle d'un contenu : la decision depend de la sonde).
func (a *API) typeLien(ctx context.Context, c cibleCast, q url.Values) string {
	switch {
	case c.hls:
		return typeHLS
	case c.genre == genreLiveTS:
		return typeTS
	case c.genre == genreVodNatif:
		if demandeDecalee(q) {
			return vod.TypeNatifDecale
		}
		return vod.TypeNatif(a.extensionContenu(ctx, strings.TrimPrefix(c.ressource, "vod:")))
	}
	return ""
}

// extensionContenu : le conteneur d'un contenu connu au catalogue. Un episode le porte dans son
// identifiant (« a:77123.mkv ») ; un film dans le catalogue (domain.Film.Extension).
func (a *API) extensionContenu(ctx context.Context, id string) string {
	_, reste, _ := strings.Cut(id, ":")
	if _, ext, episode := strings.Cut(reste, "."); episode {
		return ext
	}
	if a.opt.Video == nil {
		return ""
	}
	f, err := a.opt.Video.Film(ctx, domain.ContenuID(id))
	if err != nil {
		return ""
	}
	return f.Extension
}

// lienCast : POST /cast/lien (session). Repond le lien signe et sa date d'expiration.
func (a *API) lienCast(w http.ResponseWriter, req *http.Request) {
	if a.cast == nil {
		erreur(w, http.StatusNotImplemented, "non_disponible", "diffusion non activee (secret de signature absent)")
		return
	}
	var in struct {
		Lecture    string `json:"lecture"`
		Parametres string `json:"parametres"`
	}
	if !lireJSON(w, req, &in) {
		return
	}
	cible, ok := ressourceCast(in.Lecture)
	if !ok {
		requeteInvalide(w, "lecture doit etre /api/v1/live/<chaine>.m3u8, /api/v1/live/<chaine>.ts, /api/v1/vod/<id> ou /api/v1/vod/<id>/hls/index.m3u8")
		return
	}
	if !validerParametresCast(in.Parametres) {
		requeteInvalide(w, "parametres invalides (cap, qualite, forcer, t, client=natif)")
		return
	}
	parametres := in.Parametres
	q, _ := url.ParseQuery(parametres)
	switch {
	case cible.genre == genreVod && !cible.hls && demandeNatif(q):
		cible.genre = genreVodNatif
	case demandeNatif(q):
		// Direct ou HLS : client=natif n'a pas de sens, il est ignore (et retire du lien).
		parametres = sansClient(parametres)
	}
	sess := session(req)
	expire := a.maintenant().Add(a.castDuree()).Truncate(time.Second).UTC()
	jeton := a.cast.Sceller(porteeCast, chargeCast{session: sess.ID, ressource: cible.ressource, expire: expire}.encoder())
	u := Prefixe + "/cast/" + jeton + "/" + cible.chemin
	if parametres != "" {
		u += "?" + parametres
	}
	a.inst.Compter("cast_liens_total", 1, "type", cible.genre)
	// Jamais le jeton : la session abregee, la ressource et l'expiration suffisent.
	a.log.Info("lien de diffusion emis", "session", abreger(sess.ID), "ressource", cible.ressource, "genre", cible.genre,
		"expire", expire.Format(time.RFC3339))
	rep := map[string]string{"url": u, "expire": expire.Format(time.RFC3339)}
	if t := a.typeLien(req.Context(), cible, q); t != "" {
		rep["type"] = t
	}
	ecrireJSON(w, http.StatusOK, rep)
}

func abreger(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// servirCast : GET/HEAD /cast/{jeton}/{chemin...}. Le jeton est ouvert et verifie
// (authenticite, expiration, ressource du chemin, session encore vivante), puis la requete
// est confiee aux gestionnaires existants sous le chemin normal, avec la session imposee
// dans le contexte et, pour le direct, le prefixe signe sous lequel emettre les segments.
func (a *API) servirCast(w http.ResponseWriter, req *http.Request) {
	if a.cast == nil {
		erreur(w, http.StatusNotImplemented, "non_disponible", "diffusion non activee (secret de signature absent)")
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		erreur(w, http.StatusMethodNotAllowed, "methode_refusee", "GET ou HEAD seulement")
		return
	}
	refus := func(message string) {
		erreur(w, http.StatusUnauthorized, "jeton_invalide", message)
	}
	jeton := req.PathValue("jeton")
	charge, err := a.cast.Ouvrir(porteeCast, jeton)
	if err != nil {
		refus("lien de diffusion invalide")
		return
	}
	c, err := decoderChargeCast(charge)
	if err != nil {
		refus("lien de diffusion invalide")
		return
	}
	if a.maintenant().After(c.expire) {
		refus("lien de diffusion expire")
		return
	}
	chemin := req.PathValue("chemin")
	ressource, ok := ressourceDuChemin(chemin)
	if !ok {
		erreur(w, http.StatusNotFound, "introuvable", "route inconnue")
		return
	}
	if ressource != c.ressource {
		refus("lien de diffusion emis pour une autre ressource")
		return
	}
	if _, err := a.opt.Auth.SessionParID(req.Context(), c.session); err != nil {
		refus("session terminee")
		return
	}
	dlna := req.Header.Get(enteteDemandeDLNA) == "1"
	if chaine, ok := cheminTS(chemin); ok {
		// Televiseur DLNA (US-48) : le direct en MPEG-TS continu, au nom de la session du jeton
		// (meme moteur que la box Xtream). Un HEAD ne touche pas au fournisseur.
		capacites := req.URL.Query().Get("cap")
		if !reCapacitesTS.MatchString(capacites) {
			capacites = xtreamCapacites
		}
		if dlna {
			w = &reponseDLNA{ResponseWriter: w, fonctions: fonctionsDLNADirect}
		}
		a.directTS(w, req, fluxTS{session: c.session, chaine: chaine, capacites: capacites, origine: "cast",
			demarre: func() { a.inst.Compter("cast_flux_total", 1, "type", genreLiveTS) }})
		return
	}
	ctx := a.opt.Auth.ImposerSession(req.Context(), c.session)
	r2 := req.Clone(ctx)
	if q := req.URL.Query(); strings.HasPrefix(chemin, "vod/") && !strings.Contains(chemin, "/hls/") && demandeNatif(q) {
		// Contenu relaye tel quel (US-48, comme /movie de la couche Xtream) : Range honore ;
		// a une position (t=), le flux decale est fabrique, sans plage d'octets.
		r2.Header.Set("X-Mytv-Client", vod.ClientNatif)
		fonctions := fonctionsDLNAContenu
		if demandeDecalee(q) {
			r2.Header.Del("Range")
			fonctions = fonctionsDLNADirect
		}
		if dlna {
			w = &reponseDLNA{ResponseWriter: w, fonctions: fonctions}
		}
	}
	if strings.HasPrefix(chemin, "live/") {
		r2 = r2.WithContext(live.AvecPrefixe(ctx, Prefixe+"/cast/"+jeton+"/live"))
	}
	r2.URL.Path = Prefixe + "/" + chemin
	r2.URL.RawPath = ""
	a.mux.ServeHTTP(w, r2)
}

// ---------------------------------------------------------------- DLNA (US-48)

const (
	// enteteDemandeDLNA : un televiseur DLNA demande les fonctions du flux (« 1 »).
	enteteDemandeDLNA = "getcontentFeatures.dlna.org"
	// DLNA.ORG_OP : 01 = deplacement par plages d'octets (fichier tel quel), 00 = aucun (direct,
	// flux decale fabrique). CI=0 : non converti. FLAGS : flux continu, transferts « streaming »
	// et « background », version DLNA 1.5.
	fonctionsDLNAContenu = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	fonctionsDLNADirect  = "DLNA.ORG_OP=00;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
)

// reponseDLNA ajoute les en-tetes DLNA a une reponse reussie (200, 206) ; une erreur part sans.
// Les noms sont poses tels quels (casse DLNA d'usage) : certains televiseurs la comparent.
type reponseDLNA struct {
	http.ResponseWriter
	fonctions string
	ecrit     bool
}

func (r *reponseDLNA) WriteHeader(c int) {
	if !r.ecrit {
		r.ecrit = true
		if c == http.StatusOK || c == http.StatusPartialContent {
			h := r.ResponseWriter.Header()
			h["transferMode.dlna.org"] = []string{"Streaming"}
			h["contentFeatures.dlna.org"] = []string{r.fonctions}
		}
	}
	r.ResponseWriter.WriteHeader(c)
}

func (r *reponseDLNA) Write(b []byte) (int, error) {
	if !r.ecrit {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(b)
}

func (r *reponseDLNA) Flush() {
	if !r.ecrit {
		r.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *reponseDLNA) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func nouveauSceauCast(secret []byte) (*hls.Sceau, error) {
	if len(secret) == 0 {
		return nil, nil // diffusion non activee : les routes repondent 501
	}
	return hls.NouveauSceau(secret, libelleCastChiffrement, libelleCastNonce)
}

package vod

// Lecture HLS d'un film converti : GET /vod/{id}/hls/index.m3u8 puis ses segments.
//
// POURQUOI : un flux fabrique a la volee (remux, conversion audio, mode economie) n'a pas de
// longueur. Servi en mp4 progressif, il ne peut pas repondre aux plages d'octets ; or Safari,
// iOS et les recepteurs AirPlay n'ouvrent un fichier progressif QUE s'il y repond (premiere
// requete : « Range: bytes=0-1 », qui exige un 206). Apple prescrit HLS pour ce cas : la
// playlist et des segments qui sont de vrais fichiers, servis avec Range, Content-Length et
// types MIME standards. Chrome et Firefox gardent le flux progressif, qui leur convient.
//
// Une lecture HLS est une SESSION qui survit aux requetes : ffmpeg ecrit les segments dans un
// dossier temporaire pendant que le lecteur les demande un par un. Elle tient le bail du
// fournisseur comme une lecture progressive et s'inscrit parmi les lectures actives : un autre
// contenu de la meme session la coupe (une seule connexion chez le fournisseur). Elle s'arrete :
//   - quand une autre lecture la remplace (autre contenu, autre position ?t=) ;
//   - quand plus personne ne la lit : PauseMax sans requete tant que ffmpeg tourne (il tient la
//     connexion du fournisseur), conservationHLS une fois le film entierement converti.
// Le bail est rendu des que ffmpeg a fini : les segments sont sur le disque, le fournisseur
// n'est plus sollicite.
//
// Le deplacement suit la regle du flux progressif : la playlist demarre a `?t=` et le lecteur
// demande une nouvelle playlist pour aller plus loin que ce qui est deja converti.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"mytv/internal/domain"
	"mytv/internal/remux"
)

var (
	// ErrHLSInactif : aucun dossier de travail configure pour la lecture HLS. 501.
	ErrHLSInactif = errors.New("vod : lecture HLS non activee")
	// ErrSessionHLS : segment demande sans lecture HLS en cours pour ce contenu (lecture
	// remplacee ou expiree) : le lecteur doit redemander la playlist. 404.
	ErrSessionHLS = errors.New("vod : aucune lecture HLS en cours pour ce contenu")
)

const (
	// conservationHLS : un film entierement converti reste servi tant qu'on le lit ; sans
	// requete pendant ce temps (pause longue, lecteur ferme), le dossier est efface.
	conservationHLS = 30 * time.Minute
	// inactiviteHLSParDefaut : sans PauseMax, delai sans requete au bout duquel une conversion
	// en cours est arretee (elle tient la connexion du fournisseur).
	inactiviteHLSParDefaut = 5 * time.Minute
	// attentePlaylistParDefaut : sans PremierOctet, attente maximale du premier segment.
	attentePlaylistParDefaut = 60 * time.Second
	// veilleHLS : periode de la surveillance d'une session (inactivite, fin de ffmpeg).
	veilleHLS = 2 * time.Second
	// sondageHLS : periode de l'attente d'un fichier que ffmpeg n'a pas encore ecrit.
	sondageHLS = 100 * time.Millisecond
)

// reFichierHLS : les seuls noms servis depuis le dossier d'une session.
var reFichierHLS = regexp.MustCompile(`^(index\.m3u8|init\.mp4|seg[0-9]{5}\.(m4s|ts))$`)

// sessionHLS : une conversion HLS en cours ou terminee.
type sessionHLS struct {
	cle       string // fournisseur + session (cleSession)
	ressource string
	signature string // position, qualite et capacites : une autre signature = une autre lecture
	dossier   string
	l         *lecture
	info      infosLecture
	annule    context.CancelFunc

	dernier atomic.Int64  // derniere requete (UnixNano)
	fini    chan struct{} // ffmpeg termine (err renseignee avant la fermeture)
	err     error
	arretee chan struct{} // session arretee, dossier efface
}

func (h *sessionHLS) toucher() { h.dernier.Store(time.Now().UnixNano()) }

func (h *sessionHLS) active() bool {
	select {
	case <-h.arretee:
		return false
	default:
		return true
	}
}

// capacitesHLS : ce que l'appareil decode en plus de h264 + aac (?cap= ou X-Mytv-Capacites).
type capacitesHLS struct{ hevc, eac3, ac3 bool }

func lireCapacitesHLS(req *http.Request) capacitesHLS {
	var c capacitesHLS
	for _, v := range append([]string{req.URL.Query().Get("cap")}, req.Header.Values("X-Mytv-Capacites")...) {
		for _, x := range strings.Split(v, ",") {
			switch strings.ToLower(strings.TrimSpace(x)) {
			case "hevc":
				c.hevc = true
			case "eac3":
				c.eac3 = true
			case "ac3":
				c.ac3 = true
			}
		}
	}
	return c
}

func (c capacitesHLS) String() string {
	var p []string
	if c.hevc {
		p = append(p, "hevc")
	}
	if c.eac3 {
		p = append(p, "eac3")
	}
	if c.ac3 {
		p = append(p, "ac3")
	}
	return strings.Join(p, ",")
}

// deciderHLS juge une sonde pour un lecteur HLS d'Apple (Safari, iOS, recepteur AirPlay). Le
// fMP4 HLS porte la video h264, ou HEVC si l'appareil l'annonce, et toujours un son AAC : tout
// autre audio (AC3, EAC3, DTS...) est converti. Les recommandations HLS d'Apple exigent une piste
// AAC, et Safari sur iPhone annonce « probably » pour ec-3 mais echoue ensuite au decodage
// (« Media failed to decode », iOS 18.7, 12/12/2026) : on ne se fie donc pas a canPlayType. Une video que l'appareil ne lit pas reste refusee comme ailleurs.
// Le mode n'est jamais « direct » : la sortie est toujours une conversion HLS.
func deciderHLS(c capacitesHLS) domain.Decideur {
	return func(s *domain.Sonde) (domain.Decision, error) {
		if s == nil {
			return remux.Decider(s)
		}
		video, audio := strings.ToLower(s.CodecVideo), strings.ToLower(s.CodecAudio)
		hevc := video == "hevc" || video == "h265"
		if video == "" && audio == "" || video != "" && !(video == "h264" || video == "avc1" || hevc && c.hevc) {
			return remux.Decider(s) // le refus habituel, avec son code (HEVC...)
		}
		if audio != "" && audio != "aac" {
			return domain.Decision{Mode: domain.ModeAudioConverti,
				Raison: fmt.Sprintf("HLS : video %s recopiee, audio %s converti en aac", nomOuAucun(video), audio)}, nil
		}
		return domain.Decision{Mode: domain.ModeRemux,
			Raison: fmt.Sprintf("HLS : video %s et audio %s recopies", nomOuAucun(video), nomOuAucun(audio))}, nil
	}
}

func nomOuAucun(c string) string {
	if c == "" {
		return "aucune"
	}
	return c
}

// dossierHLS : le dossier des sessions, cree a la premiere lecture HLS.
func (s *Service) dossierHLS() (string, error) {
	if s.r.DossierHLS == "" {
		return "", ErrHLSInactif
	}
	d, err := filepath.Abs(s.r.DossierHLS)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	return d, nil
}

// NettoyerHLS efface les dossiers laisses par un arret brutal. A appeler au demarrage.
func NettoyerHLS(dossier string) {
	if dossier == "" {
		return
	}
	entrees, err := os.ReadDir(dossier)
	if err != nil {
		return
	}
	for _, e := range entrees {
		if e.Type().IsDir() && strings.HasPrefix(e.Name(), "vod-") {
			_ = os.RemoveAll(filepath.Join(dossier, e.Name()))
		}
	}
}

func (s *Service) sessionHLSDe(cle string) *sessionHLS {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hls[cle]
}

// ServirHLS repond a GET/HEAD /vod/{id}/hls/{fichier}. Meme contrat d'erreur que Servir :
// une erreur rendue n'a rien ecrit, l'appelant repond StatutHTTP(err).
func (s *Service) ServirHLS(w http.ResponseWriter, req *http.Request, session string, id domain.ContenuID, fichier string) error {
	if !reFichierHLS.MatchString(fichier) {
		return domain.ErrNonTrouve
	}
	fid, _, _ := strings.Cut(string(id), ":")
	if _, ok := s.srcs[fid]; !ok {
		return domain.ErrNonTrouve
	}
	cle := cleSession(fid, session)
	if fichier != remux.NomPlaylistHLS {
		h := s.sessionHLSDe(cle)
		if h == nil || h.ressource != string(id) || !h.active() {
			return ErrSessionHLS
		}
		h.toucher()
		return s.servirFichierHLS(w, req, h, fichier)
	}
	h, err := s.sessionPourPlaylist(req, session, id, cle)
	if err != nil {
		return err
	}
	return s.servirPlaylist(w, req, h)
}

// sessionPourPlaylist rend la session qui sert cette playlist : celle en cours si elle a la
// meme signature (le lecteur relit la playlist d'un flux EVENT toutes les quelques secondes),
// une nouvelle sinon.
func (s *Service) sessionPourPlaylist(req *http.Request, session string, id domain.ContenuID, cle string) (*sessionHLS, error) {
	t, err := positionDemandee(req)
	if err != nil {
		return nil, err
	}
	ecoDemande, err := qualiteEcoDemandee(req)
	if err != nil {
		return nil, err
	}
	caps := lireCapacitesHLS(req)
	signature := fmt.Sprintf("%d|%t|%s", t.Milliseconds(), ecoDemande, caps)
	if h := s.sessionHLSDe(cle); h != nil && h.ressource == string(id) && h.signature == signature && h.active() {
		h.toucher()
		return h, nil
	}
	racine, err := s.dossierHLS()
	if err != nil {
		return nil, err
	}

	// La session vit au-dela de la requete qui l'ouvre : son contexte n'en herite que les
	// valeurs. Tant qu'elle demarre, le depart du client l'annule (personne ne la lira).
	sctx, annule := context.WithCancel(context.WithoutCancel(req.Context()))
	sctx = context.WithValue(sctx, cleDemande{}, demande{session: session, ressource: string(id)})
	demarrage := context.AfterFunc(req.Context(), annule)
	ok := false
	defer func() {
		demarrage()
		if !ok {
			annule()
		}
	}()

	m, err := s.resoudre(sctx, id)
	if err != nil {
		return nil, err
	}
	l := &lecture{ressource: string(id), annule: annule, fini: make(chan struct{})}
	cedent := s.entrer(cle, l)
	sortie := false
	quitter := func() {
		if !sortie {
			sortie = true
			s.sortir(cle, l)
		}
	}
	defer func() {
		if !ok {
			quitter()
		}
	}()
	if err := s.attendreFin(sctx, cedent); err != nil {
		return nil, err
	}
	o, err := s.ouvrir(sctx, req, m, session, l, t, ecoDemande, deciderHLS(caps))
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ok {
			o.fermer()
		}
	}()
	dossier, err := os.MkdirTemp(racine, "vod-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ok {
			_ = os.RemoveAll(dossier)
		}
	}()
	mode := o.dec.Mode
	if mode == domain.ModeDirect {
		mode = domain.ModeRemux // un mp4 lisible est recopie tel quel dans les segments
	}
	tache := domain.TacheRemux{Source: o.src, Mode: mode, Debut: o.t, HEVC: o.info.hevc, AudioAAC: o.info.aac,
		SautEnLecture: o.info.replay, HLS: dossier}
	var p domain.Processus
	if o.info.eco {
		p, err = s.dep.Lanceur.(lanceurEco).LancerEco(sctx, tache, s.r.Eco)
	} else {
		p, err = s.dep.Lanceur.Lancer(sctx, tache)
	}
	if err != nil {
		return nil, err
	}
	info := o.info
	info.mode = mode
	h := &sessionHLS{cle: cle, ressource: string(id), signature: signature, dossier: dossier, l: l, info: info,
		annule: annule, fini: make(chan struct{}), arretee: make(chan struct{})}
	h.toucher()
	s.mu.Lock()
	if s.hls == nil {
		s.hls = map[string]*sessionHLS{}
	}
	s.hls[cle] = h
	s.mu.Unlock()
	ok = true
	s.inst.Compter("vod_hls_sessions_total", 1, "mode", string(o.modeAffiche))
	go func() {
		err := p.Attendre()
		if err != nil {
			// La vraie cause est souvent chez le fournisseur (407 epuise, page d'erreur...).
			if e, ok := p.(interface{ ErreurSource() error }); ok && e.ErreurSource() != nil {
				err = e.ErreurSource()
			}
		}
		h.err = err
		close(h.fini)
		if l.bail != nil && sctx.Err() == nil {
			// Tout est sur le disque : la place du fournisseur est rendue sans attendre la fin
			// de la lecture (Liberer est idempotent ; sortir le refera sans effet).
			l.bail.Liberer()
		}
	}()
	go s.veillerHLS(sctx, h, p, o, quitter)
	return h, nil
}

// veillerHLS arrete la session quand elle est remplacee ou que plus personne ne la lit, puis
// rend tout : ffmpeg, fichier prepare, bail, dossier.
func (s *Service) veillerHLS(ctx context.Context, h *sessionHLS, p domain.Processus, o *ouverture, quitter func()) {
	inactivite := s.r.PauseMax
	if inactivite <= 0 {
		inactivite = inactiviteHLSParDefaut
	}
	tic := time.NewTicker(veilleHLS)
	defer tic.Stop()
	raison := "remplacee"
boucle:
	for {
		select {
		case <-ctx.Done():
			break boucle
		case <-tic.C:
			calme := time.Since(time.Unix(0, h.dernier.Load()))
			select {
			case <-h.fini:
				if calme > conservationHLS {
					raison = "inactive"
					break boucle
				}
			default:
				if calme > inactivite {
					raison = "inactive pendant la conversion"
					break boucle
				}
			}
		}
	}
	h.annule()
	p.Arreter()
	<-h.fini
	s.mu.Lock()
	if s.hls[h.cle] == h {
		delete(s.hls, h.cle)
	}
	s.mu.Unlock()
	close(h.arretee)
	o.fermer()
	quitter()
	_ = os.RemoveAll(h.dossier)
	s.log.Info("lecture HLS terminee", "film", h.ressource, "raison", raison)
}

// servirPlaylist attend que la playlist annonce au moins un segment, puis la sert.
func (s *Service) servirPlaylist(w http.ResponseWriter, req *http.Request, h *sessionHLS) error {
	attente := s.r.PremierOctet
	if attente <= 0 {
		attente = attentePlaylistParDefaut
	}
	ctx, fin := context.WithTimeout(req.Context(), attente)
	defer fin()
	chemin := filepath.Join(h.dossier, remux.NomPlaylistHLS)
	for {
		if contenu, err := os.ReadFile(chemin); err == nil && playlistPrete(contenu) {
			contenu = avecDebut(contenu)
			h.toucher()
			en := w.Header()
			en.Set("Content-Type", "application/vnd.apple.mpegurl")
			en.Set("Cache-Control", "no-cache, no-store")
			h.info.poser(en)
			en.Set("Content-Length", fmt.Sprint(len(contenu)))
			w.WriteHeader(http.StatusOK)
			if req.Method != http.MethodHead {
				_, _ = w.Write(contenu)
			}
			return nil
		}
		select {
		case <-h.fini:
			// ffmpeg a fini sans rien annoncer : la cause est chez le fournisseur ou dans le
			// fichier. Une derniere lecture (il a pu ecrire la playlist en sortant).
			if contenu, err := os.ReadFile(chemin); err == nil && playlistPrete(contenu) {
				continue
			}
			h.annule()
			if h.err != nil {
				return h.err
			}
			return fmt.Errorf("%w : ffmpeg n'a produit aucun segment", ErrReponseAmont)
		case <-h.arretee:
			return ErrSessionHLS
		case <-ctx.Done():
			if req.Context().Err() != nil {
				return req.Context().Err()
			}
			h.annule()
			return fmt.Errorf("%w : aucun segment dans le delai", ErrReponseAmont)
		case <-time.After(sondageHLS):
		}
	}
}

// avecDebut ajoute EXT-X-START au debut de la playlist. POURQUOI : une playlist sans
// EXT-X-ENDLIST est un flux en cours, et un lecteur HLS commence alors pres de sa FIN (RFC 8216,
// 6.3.3) : le film aurait demarre a la derniere minute convertie. TIME-OFFSET=0 : depuis le debut.
func avecDebut(b []byte) []byte {
	const debut = "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n"
	if strings.Contains(string(b), "#EXT-X-START") {
		return b
	}
	premiere, reste, _ := strings.Cut(string(b), "\n")
	return []byte(premiere + "\n" + debut + reste)
}

// playlistPrete : une playlist complete (ffmpeg l'ecrit par renommage) qui annonce un segment.
func playlistPrete(b []byte) bool {
	return len(b) > 0 && b[len(b)-1] == '\n' && strings.HasPrefix(string(b), "#EXTM3U") && strings.Contains(string(b), "#EXTINF")
}

// servirFichierHLS sert init.mp4 ou un segment : un vrai fichier, avec Range, Content-Length
// et If-Range (http.ServeContent). Un segment annonce existe toujours (temp_file : il n'est
// renomme qu'une fois complet) ; un segment pas encore produit est attendu un moment.
func (s *Service) servirFichierHLS(w http.ResponseWriter, req *http.Request, h *sessionHLS, fichier string) error {
	chemin := filepath.Join(h.dossier, fichier)
	ctx, fin := context.WithTimeout(req.Context(), attentePlaylistParDefaut)
	defer fin()
	for {
		f, err := os.Open(chemin)
		if err == nil {
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			en := w.Header()
			en.Set("Content-Type", "video/iso.segment")
			if strings.HasSuffix(fichier, ".ts") {
				en.Set("Content-Type", "video/mp2t")
			}
			if fichier == remux.NomInitHLS {
				en.Set("Content-Type", "video/mp4")
			}
			en.Set("Cache-Control", "private, max-age=3600")
			http.ServeContent(w, req, "", st.ModTime(), f)
			s.inst.Compter("vod_octets_total", float64(st.Size()), "mode", "hls")
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-h.fini:
			if _, err := os.Stat(chemin); err == nil {
				continue
			}
			return domain.ErrNonTrouve
		case <-h.arretee:
			return ErrSessionHLS
		case <-ctx.Done():
			if req.Context().Err() != nil {
				return req.Context().Err()
			}
			return domain.ErrNonTrouve
		case <-time.After(sondageHLS):
		}
	}
}

// ArreterHLS arrete toutes les lectures HLS et attend qu'elles aient tout rendu (ffmpeg, bail,
// dossier). Arret du service et tests.
func (s *Service) ArreterHLS() {
	s.mu.Lock()
	var toutes []*sessionHLS
	for _, h := range s.hls {
		toutes = append(toutes, h)
	}
	s.mu.Unlock()
	for _, h := range toutes {
		h.annule()
		<-h.arretee
	}
}

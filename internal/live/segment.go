package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"mytv/internal/domain"
	"mytv/internal/hls"
)

func (r *Relais) routeSegment(w http.ResponseWriter, req *http.Request) {
	chaine := req.PathValue("chaine")
	if !reChaine.MatchString(chaine) {
		http.Error(w, "chaine invalide", http.StatusBadRequest)
		return
	}
	// Segment produit par ffmpeg (fichier local) : jeton d'un autre domaine que ceux du fournisseur.
	if nom, ok := r.nomSegmentLocal(chaine, req.PathValue("jeton")); ok {
		r.servirSegmentLocal(w, req, chaine, nom)
		return
	}
	cible, err := r.hls.Resoudre(chaine, req.PathValue("jeton"))
	switch {
	case errors.Is(err, hls.ErrInconnu):
		http.Error(w, "segment inconnu (playlist a recharger)", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, "jeton refuse", http.StatusForbidden)
		return
	}

	if err := r.hotes.VerifierURL(req.Context(), cible.URL); err != nil {
		r.journal.Warn("segment refuse : hote non autorise", "chaine", chaine, "erreur", err)
		http.Error(w, "hote du segment non autorise", http.StatusForbidden)
		return
	}

	entetes := http.Header{}
	if v := req.Header.Get("Range"); v != "" {
		entetes.Set("Range", v)
	}
	// Une reponse partielle ne se range pas dans le cache, et un segment complet du
	// cache ne repond pas a une demande d'intervalle : on laisse alors le fournisseur faire.
	cachable := len(entetes) == 0
	// Un flux redemarre reutilise des noms de segments (« _5.ts ») pour un AUTRE contenu :
	// la cle de cache porte l'epoque pour ne jamais servir l'ancien.
	cle := cible.Cle + "#" + strconv.Itoa(r.epoque(chaine))
	servirCache := func(source string) bool {
		corps, typ, ok := r.segments.lire(cle)
		if !ok {
			return false
		}
		w.Header().Set("Content-Type", typ)
		w.Header().Set("Content-Length", strconv.Itoa(len(corps)))
		w.Header().Set("X-Relais", source)
		r.inst.Compter("live_segments_total", 1, "source", source)
		w.Write(corps)
		return true
	}
	if cachable {
		if servirCache("cache") {
			return
		}
		// En cours d'anticipation : on l'attend plutot que de le telecharger une seconde fois.
		if r.attendreAnticipation(req.Context(), cle) && servirCache("anticipe") {
			return
		}
		if req.Context().Err() != nil {
			return
		}
	}

	bail, ok := r.bail(w, req, chaine)
	if !ok {
		return
	}
	// Ce telechargement occupe une des places de la chaine (l'anticipation en tient compte).
	defer r.compterSegmentLecteur(chaine)()

	debut := time.Now()
	var rep *http.Response
	var fin context.CancelFunc
	// Patience COURTE sur un segment : le lecteur a un tampon de ~30 s et abandonne une
	// requete sans premier octet au bout de ~15 s. Patienter 40 s ici (comme pour une
	// playlist) le laissait relancer six fois la meme demande, chacune patientant a son
	// tour. Au-dela de bail.patience_segment, un 503 avec Retry-After lui dit quoi faire.
	err = r.avecEssaisPatience(req.Context(), chaine, r.opt.Reseau.EssaisSegment, r.patienceSegment(), bail.Renouveler, func(ctx context.Context) error {
		var err error
		rep, fin, err = r.requete(ctx, cible.URL, entetes, r.opt.Reseau.DelaiSegment.Std())
		if err != nil {
			return err
		}
		if rep.StatusCode != http.StatusOK && rep.StatusCode != http.StatusPartialContent {
			code := rep.StatusCode
			rep.Body.Close()
			fin()
			return fmt.Errorf("%w : segment refuse (HTTP %d)", domain.ErrAmont, code)
		}
		return nil
	})
	if err != nil {
		if req.Context().Err() != nil {
			return
		}
		r.inst.Compter("live_segments_total", 1, "source", "erreur")
		r.journal.Warn("segment echec", "chaine", chaine, "ms", time.Since(debut).Milliseconds(), "erreur", err)
		if r.opt.Occupation.Repondre(w, r.demande(req.Context(), chaine), err) {
			return
		}
		// 401/403 sur un SEGMENT : l'adresse porte un jeton a duree de vie courte chez le
		// fournisseur ; un segment trop ancien (lecteur en pause, retour en arriere, playlist
		// de secours) est refuse alors que le compte est parfaitement valide. Mesure reelle :
		// des salves de 5 refus a 0,2 s alors que `user_info` annoncait un compte actif.
		// Ce n'est donc PAS un refus du compte : ni message « abonnement expire » dans
		// l'interface, ni signalement a la supervision (qui declarait le compte refuse
		// pendant 2 h). Un refus d'adresse (458) reste, lui, un vrai refus.
		if errors.Is(err, domain.ErrIdentifiants) {
			// Apres des succes consecutifs de cette chaine, c'est aussi la trace d'une prise de place.
			r.opt.Occupation.Refus(r.demande(req.Context(), chaine), "segment_refuse")
			r.inst.Compter("live_segments_expires_total", 1)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Mytv-Erreur", "segment_expire")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":"segment_expire","message":"adresse du segment expiree chez le fournisseur"}` + "\n"))
			return
		}
		if r.refusFournisseur(w, err) {
			return
		}
		http.Error(w, "segment indisponible", http.StatusBadGateway)
		return
	}
	defer fin()
	defer rep.Body.Close()
	r.opt.Occupation.Succes(r.demande(req.Context(), chaine))

	typ := rep.Header.Get("Content-Type")
	// Une sous-playlist (playlist maitresse) doit etre reecrite, pas copiee (CA4 d'US-06).
	if strings.Contains(strings.ToLower(typ), "mpegurl") || strings.HasSuffix(strings.ToLower(strings.Split(cible.URL, "?")[0]), ".m3u8") {
		r.servirSousPlaylist(w, req, rep, chaine, cible.URL)
		return
	}

	if typ != "" {
		w.Header().Set("Content-Type", typ)
	}
	for _, h := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := rep.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(rep.StatusCode)

	complet, clientParti := r.copier(w, req.Context(), rep, cachable && rep.StatusCode == http.StatusOK, cle, typ)
	if clientParti {
		// Le bail n'est PAS libere ici. POURQUOI : hls.js annule des segments en vol pour
		// ses propres raisons (changement de niveau, saut, purge de tampon, delai) sans
		// que le spectateur ait quitte la chaine ; rendre la place a ce moment laissait une
		// autre session la prendre et coupait la lecture. La fin de lecture passe par la
		// route /fin (FinDeLecture) ou par l'expiration du bail.
		return
	}
	if complet {
		r.st.noterSegment(time.Since(debut))
		r.inst.Observer("live_duree_amont_secondes", time.Since(debut).Seconds(), "type", "segment")
		r.inst.Compter("live_segments_total", 1, "source", "amont")
		r.journal.Info("segment", "chaine", chaine, "ms", time.Since(debut).Milliseconds())
	}
}

// limiteSegmentCache : taille maximale d'un segment garde en cache (chemin du lecteur comme
// anticipation) : une part du cache, pour qu'un gros segment ne le vide pas a lui seul.
func (r *Relais) limiteSegmentCache() int64 {
	return int64(r.opt.Live.CacheSegments.Octets / r.opt.Live.PartMaxSegment)
}

// copier envoie le corps au client en flux, et en garde une copie si le segment
// est complet et de taille raisonnable (pour servir un nouvel essai du lecteur sans
// retourner chez le fournisseur). Il dit si la copie est complete et si le CLIENT
// est parti (ecriture en echec ou requete annulee).
func (r *Relais) copier(w http.ResponseWriter, ctx context.Context, rep *http.Response, garder bool, cle, typ string) (complet, clientParti bool) {
	limite := r.limiteSegmentCache()
	if rep.ContentLength > limite {
		garder = false
	}
	var copie []byte
	buf := make([]byte, r.opt.Live.TailleTampon)
	flusher, _ := w.(http.Flusher)
	for {
		n, errLect := rep.Body.Read(buf)
		if n > 0 {
			if _, errEcr := w.Write(buf[:n]); errEcr != nil {
				return false, true // on n'enregistre pas un segment partiel
			}
			if garder {
				if int64(len(copie)+n) > limite {
					garder, copie = false, nil
				} else {
					copie = append(copie, buf[:n]...)
				}
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if errLect != nil {
			if errors.Is(errLect, io.EOF) {
				if garder && (rep.ContentLength < 0 || int64(len(copie)) == rep.ContentLength) {
					r.segments.ecrire(cle, copie, typ)
				}
				return true, false
			}
			if ctx.Err() != nil {
				return false, true
			}
			r.journal.Warn("segment interrompu", "erreur", errLect)
			return false, false
		}
	}
}

func (r *Relais) servirSousPlaylist(w http.ResponseWriter, req *http.Request, rep *http.Response, chaine, cible string) {
	corps, err := io.ReadAll(io.LimitReader(rep.Body, int64(r.opt.Live.TaillePlaylistMax)))
	if err != nil {
		http.Error(w, "sous-playlist illisible", http.StatusBadGateway)
		return
	}
	base, _ := url.Parse(cible)
	if rep.Request != nil && rep.Request.URL != nil {
		base = rep.Request.URL
	}
	// Portee propre a la rendition : deux renditions peuvent nommer leurs segments pareil.
	portee := chaine + "/" + path.Base(base.Path)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, r.hls.Reecrire(r.prefixeSegments(req.Context(), chaine), portee, base, string(corps)))
}

func (r *Relais) routeEtat(w http.ResponseWriter, req *http.Request) {
	// Les statistiques disent qui lit quoi et quand le fournisseur flanche : un
	// administrateur seulement. Refus par defaut si EstAdmin n'est pas fourni.
	if r.opt.EstAdmin == nil || !r.opt.EstAdmin(req) {
		http.Error(w, "reserve aux administrateurs", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(r.Etat())
}

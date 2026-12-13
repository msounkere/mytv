package live

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"mytv/internal/domain"
	"mytv/internal/hls"
)

// Anticipation des segments du direct (13/12/2026).
//
// POURQUOI : pendant les grands evenements, le fournisseur met jusqu'a 9-12 s a livrer un
// segment de 10 s, et le lecteur finit a sec. Mesure hors evenement : ~2 s par segment quelle
// que soit sa taille, l'essentiel en attente du premier octet ; deux segments a la fois font
// passer le debit de 12 a 16-18 Mbit/s, sans aucun refus du fournisseur (une connexion
// d'abonnement n'est pas comptee deux fois). Le relais telecharge donc les segments RECENTS
// des que la playlist les annonce, jusqu'a `simultanes` a la fois PAR CHAINE (les segments
// demandes par le lecteur comptes), et les range dans le cache sous la cle que le lecteur
// cherchera. Un segment demande pendant son anticipation attend celle-ci au lieu d'etre
// telecharge deux fois.
//
// Garde-fou : un refus du fournisseur pendant une anticipation (place occupee, 4xx, 5xx)
// ramene la chaine a UN telechargement a la fois pendant reculAnticipation.

// segmentsAnticipes : segments les plus recents de la playlist a anticiper. Le lecteur
// demarre trois segments derriere le direct (liveSyncDurationCount) : ce sont eux.
const segmentsAnticipes = 3

// reculAnticipation : duree du retour a un seul telechargement apres un refus.
const reculAnticipation = 10 * time.Minute

type anticipations struct {
	mu        sync.Mutex
	enVol     map[string]chan struct{} // cle de cache -> ferme a la fin du telechargement
	parChaine map[string]int           // telechargements de segments en cours, lecteur compris
	seul      map[string]time.Time     // chaine -> un seul telechargement jusqu'a cette heure
}

func nouvellesAnticipations() *anticipations {
	return &anticipations{enVol: map[string]chan struct{}{}, parChaine: map[string]int{}, seul: map[string]time.Time{}}
}

// simultanes : telechargements de segments permis en ce moment pour la chaine (sous mu).
func (r *Relais) simultanes(chaine string) int {
	if r.opt.Horloge().Before(r.ant.seul[chaine]) {
		return 1
	}
	return max(1, r.opt.Live.Anticipation.Simultanes)
}

// bailActif : faux si le bail dit avoir perdu sa place (rendue ou expiree).
func bailActif(b domain.Bail) bool {
	a, ok := b.(interface{ Actif() bool })
	return !ok || a.Actif()
}

// anticiper lance, sans attendre, le telechargement des segments recents absents du cache.
// Appele a chaque playlist servie en mode direct, avec le bail de la lecture : chaque
// telechargement passe par lui (renouvele), comme toute requete au fournisseur.
func (r *Relais) anticiper(chaine string, segs []hls.Cible, bail domain.Bail) {
	if r.opt.Live.Anticipation.Desactivee || len(segs) == 0 || !bailActif(bail) {
		return
	}
	epoque := strconv.Itoa(r.epoque(chaine))
	r.ant.mu.Lock()
	defer r.ant.mu.Unlock()
	for _, s := range segs[max(0, len(segs)-segmentsAnticipes):] {
		if r.ant.parChaine[chaine] >= r.simultanes(chaine) {
			return
		}
		cle := s.Cle + "#" + epoque
		if _, ok := r.ant.enVol[cle]; ok {
			continue
		}
		if _, _, ok := r.segments.lire(cle); ok {
			continue
		}
		fini := make(chan struct{})
		r.ant.enVol[cle] = fini
		r.ant.parChaine[chaine]++
		r.taches.Add(1)
		go r.telechargerAnticipe(chaine, s, cle, fini, bail)
	}
}

func (r *Relais) telechargerAnticipe(chaine string, s hls.Cible, cle string, fini chan struct{}, bail domain.Bail) {
	defer r.taches.Done()
	defer func() {
		r.ant.mu.Lock()
		delete(r.ant.enVol, cle)
		r.ant.parChaine[chaine]--
		if r.ant.parChaine[chaine] <= 0 {
			delete(r.ant.parChaine, chaine)
		}
		r.ant.mu.Unlock()
		close(fini)
	}()
	ctx, annuler := context.WithTimeout(r.base, r.opt.Reseau.DelaiSegment.Std())
	defer annuler()
	if err := r.hotes.VerifierURL(ctx, s.URL); err != nil {
		return
	}
	// La lecture a quitte la chaine depuis : rien a telecharger pour elle.
	if !bailActif(bail) {
		return
	}
	bail.Renouveler()
	debut := time.Now()
	rep, fin, err := r.requete(ctx, s.URL, http.Header{}, r.opt.Reseau.DelaiSegment.Std())
	refus := func(detail string) {
		// Le fournisseur refuse : plus qu'un telechargement a la fois sur cette chaine.
		r.ant.mu.Lock()
		r.ant.seul[chaine] = r.opt.Horloge().Add(reculAnticipation)
		r.ant.mu.Unlock()
		r.inst.Compter("live_segments_anticipes_total", 1, "resultat", "refus")
		r.journal.Warn("anticipation refusee : un seul telechargement a la fois", "chaine", chaine,
			"refus", detail, "pendant", reculAnticipation.String())
	}
	if err != nil {
		// Le client du fournisseur traduit deja 407 (place occupee), 458, 401/403 en erreurs.
		// Une lenteur ou un 5xx (ErrAmont) n'est pas un refus : c'est le quotidien des soirs de match.
		if errors.Is(err, domain.ErrRefuseConnexions) || errors.Is(err, domain.ErrRefuseIP) || errors.Is(err, domain.ErrIdentifiants) {
			refus(err.Error())
			return
		}
		r.inst.Compter("live_segments_anticipes_total", 1, "resultat", "erreur")
		return
	}
	defer fin()
	defer rep.Body.Close()
	if rep.StatusCode != http.StatusOK {
		refus("HTTP " + strconv.Itoa(rep.StatusCode))
		return
	}
	corps, err := io.ReadAll(io.LimitReader(rep.Body, int64(r.opt.Live.CacheSegments.Octets)+1))
	if err != nil || len(corps) > r.opt.Live.CacheSegments.Octets ||
		(rep.ContentLength > 0 && int64(len(corps)) != rep.ContentLength) {
		r.inst.Compter("live_segments_anticipes_total", 1, "resultat", "incomplet")
		return
	}
	r.segments.ecrire(cle, corps, rep.Header.Get("Content-Type"))
	r.st.noterSegment(time.Since(debut))
	r.inst.Observer("live_duree_amont_secondes", time.Since(debut).Seconds(), "type", "segment")
	r.inst.Compter("live_segments_anticipes_total", 1, "resultat", "ok")
	r.journal.Info("segment anticipe", "chaine", chaine, "ms", time.Since(debut).Milliseconds())
}

// attendreAnticipation : si le segment est en cours d'anticipation, l'attend (borne par le
// contexte du lecteur) ; vrai s'il y en avait une.
func (r *Relais) attendreAnticipation(ctx context.Context, cle string) bool {
	r.ant.mu.Lock()
	fini, ok := r.ant.enVol[cle]
	r.ant.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case <-fini:
	case <-ctx.Done():
	}
	return true
}

// compterSegmentLecteur : un telechargement de segment demande par le lecteur occupe une des
// places de la chaine. Rend la fonction qui la libere.
func (r *Relais) compterSegmentLecteur(chaine string) func() {
	r.ant.mu.Lock()
	r.ant.parChaine[chaine]++
	r.ant.mu.Unlock()
	return func() {
		r.ant.mu.Lock()
		r.ant.parChaine[chaine]--
		if r.ant.parChaine[chaine] <= 0 {
			delete(r.ant.parChaine, chaine)
		}
		r.ant.mu.Unlock()
	}
}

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
// Garde-fous :
//   - un refus du fournisseur pendant une anticipation (place occupee, adresse ou identifiants
//     refuses, ou toute reponse autre que 200) ramene la chaine a UN telechargement a la fois
//     pendant reculAnticipation ; une lenteur ou une panne (ErrAmont) n'est pas un refus ;
//   - l'abonnement n'a qu'une connexion : changer de chaine (zapper) ou quitter la lecture
//     ANNULE les anticipations des autres chaines, pour que le fournisseur ne voie jamais deux
//     chaines a la fois ;
//   - une anticipation ne part que si la session qui l'a declenchee lit ENCORE cette chaine et
//     si c'est la chaine du dernier zapping (verifie sous verrou : une playlist de l'ancienne
//     chaine qui finit apres le zapping ne relance rien) ;
//   - l'anticipation ne part que si la chaine a moins de `simultanes` telechargements en cours,
//     ceux du lecteur compris ; un segment demande par le lecteur, lui, n'attend jamais une
//     place ;
//   - elle ne prend une place du semaphore amont que si elle est libre tout de suite ET qu'il
//     en reste une apres elle : elle n'est jamais devant une playlist ou un segment du lecteur ;
//   - un segment anticipe obeit a la meme limite de taille que le cache du chemin normal ;
//   - la fin de lecture d'une session n'arrete les anticipations de la chaine que si plus
//     aucune session ne la lit.

// segmentsAnticipes : segments les plus recents de la playlist a anticiper. Le lecteur
// demarre trois segments derriere le direct (liveSyncDurationCount) : ce sont eux.
const segmentsAnticipes = 3

// reculAnticipation : duree du retour a un seul telechargement apres un refus.
const reculAnticipation = 10 * time.Minute

// vol : une anticipation en cours.
type vol struct {
	chaine  string
	fini    chan struct{} // ferme a la fin du telechargement
	annuler context.CancelFunc
}

type anticipations struct {
	mu        sync.Mutex
	enVol     map[string]*vol      // cle de cache -> anticipation en cours
	parChaine map[string]int       // telechargements de segments en cours, lecteur compris
	seul      map[string]time.Time // chaine -> un seul telechargement jusqu'a cette heure
	// zappee : chaine du dernier zapping ; seule elle peut etre anticipee. « aucune » au depart :
	// tant que rien n'a zappe, toute chaine est permise.
	zappee string
	aZappe bool
}

func nouvellesAnticipations() *anticipations {
	return &anticipations{enVol: map[string]*vol{}, parChaine: map[string]int{}, seul: map[string]time.Time{}}
}

// annulerAnticipationsSauf arrete les anticipations des chaines que plus aucune session ne
// lit (`lues`) ; `chaine` est celle que la session vient de demander.
func (r *Relais) annulerAnticipationsSauf(chaine string, lues map[string]struct{}) {
	r.ant.mu.Lock()
	defer r.ant.mu.Unlock()
	r.ant.zappee, r.ant.aZappe = chaine, true
	for _, v := range r.ant.enVol {
		if _, lue := lues[v.chaine]; !lue {
			v.annuler()
		}
	}
}

// annulerAnticipationsDe arrete les anticipations de `chaine` (fin de lecture : l'appelant a
// verifie que plus aucune session ne la lit).
func (r *Relais) annulerAnticipationsDe(chaine string) {
	r.ant.mu.Lock()
	defer r.ant.mu.Unlock()
	for _, v := range r.ant.enVol {
		if v.chaine == chaine {
			v.annuler()
		}
	}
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
func (r *Relais) anticiper(session, chaine string, segs []hls.Cible, bail domain.Bail) {
	if r.opt.Live.Anticipation.Desactivee || len(segs) == 0 || !bailActif(bail) {
		return
	}
	epoque := strconv.Itoa(r.epoque(chaine))
	// Ordre des verrous : r.mu puis r.ant.mu (FinDeLecture fait de meme). Tenir r.mu pendant
	// l'enregistrement garantit qu'une fin de lecture ou un zapping vu ici ne laisse rien partir.
	r.mu.Lock()
	defer r.mu.Unlock()
	if l, ok := r.courante[session]; !ok || l.chaine != chaine {
		return // la session a quitte la chaine depuis cette playlist
	}
	r.ant.mu.Lock()
	defer r.ant.mu.Unlock()
	if r.ant.aZappe && r.ant.zappee != chaine {
		return // une autre chaine a ete demandee depuis : une seule connexion
	}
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
		ctx, annuler := context.WithTimeout(r.base, r.opt.Reseau.DelaiSegment.Std())
		v := &vol{chaine: chaine, fini: make(chan struct{}), annuler: annuler}
		r.ant.enVol[cle] = v
		r.ant.parChaine[chaine]++
		r.taches.Add(1)
		go r.telechargerAnticipe(ctx, s, cle, v, bail)
	}
}

func (r *Relais) telechargerAnticipe(ctx context.Context, s hls.Cible, cle string, v *vol, bail domain.Bail) {
	chaine := v.chaine
	defer r.taches.Done()
	defer v.annuler()
	defer func() {
		r.ant.mu.Lock()
		delete(r.ant.enVol, cle)
		r.ant.parChaine[chaine]--
		if r.ant.parChaine[chaine] <= 0 {
			delete(r.ant.parChaine, chaine)
		}
		r.ant.mu.Unlock()
		close(v.fini)
	}()
	if err := r.hotes.VerifierURL(ctx, s.URL); err != nil {
		return
	}
	// La lecture a quitte la chaine depuis : rien a telecharger pour elle.
	if !bailActif(bail) {
		return
	}
	bail.Renouveler()
	debut := time.Now()
	rep, fin, err := r.requeteFacultative(ctx, s.URL, http.Header{}, r.opt.Reseau.DelaiSegment.Std())
	if errors.Is(err, errSemaphorePlein) {
		r.inst.Compter("live_segments_anticipes_total", 1, "resultat", "sans_place")
		return
	}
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
		resultat := "erreur"
		if ctx.Err() != nil {
			resultat = "annule"
		}
		r.inst.Compter("live_segments_anticipes_total", 1, "resultat", resultat)
		return
	}
	defer fin()
	defer rep.Body.Close()
	if rep.StatusCode != http.StatusOK {
		refus("HTTP " + strconv.Itoa(rep.StatusCode))
		return
	}
	limite := r.limiteSegmentCache()
	corps, err := io.ReadAll(io.LimitReader(rep.Body, limite+1))
	if err != nil || int64(len(corps)) > limite ||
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
	v, ok := r.ant.enVol[cle]
	r.ant.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case <-v.fini:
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

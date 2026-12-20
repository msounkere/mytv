package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Le damier du direct continu (box Xtream, televiseur DLNA).
//
// POURQUOI : le direct etait recopie segment par segment, un seul a la fois. Quand le
// fournisseur tardait sur UN segment (arrete en plein milieu, 19/12 22:54 : deux segments
// perdus apres 20 s d'attente chacun), la box ne recevait plus rien et finissait par se
// reconnecter, alors que le segment suivant etait deja publie et arrivait en 2 s.
//
// Le damier telecharge les segments EN PARALLELE (comme Streamlink, --stream-segment-threads)
// et les ecrit DANS L'ORDRE :
//   - tsParallele segments au plus sont demandes en meme temps, celui de tete compris ;
//   - un segment de tete encore incomplet apres tsRelance est redemande une fois (une
//     connexion neuve repart souvent la ou l'autre est bloquee) : la premiere copie complete gagne ;
//   - apres tsAbandon, il est abandonne SI un segment suivant est deja pret (une ou deux
//     secondes d'image en moins plutot qu'une image figee) ; sinon on l'attend encore ;
//   - un segment n'est ecrit vers la box qu'entier : les paquets nuls du bourrage tombent
//     donc toujours entre deux segments, jamais au milieu d'un paquet de 188 octets.
//
// Chaque demande passe par le relais du direct (bail de la session, cache, noeud), comme avant.

// Variables pour les tests.
var (
	tsParallele    = 2
	tsRelance      = 5 * time.Second
	tsAbandon      = 10 * time.Second
	tsSurveillance = 250 * time.Millisecond // cadence des controles pendant l'attente de la tete
)

// tsSegmentMax : taille maximale d'un segment garde en memoire (un segment de direct fait
// quelques Mo ; au-dela, la reponse est anormale et le segment est ecarte).
const tsSegmentMax = 32 << 20

// errSegmentTropGros arrete la copie d'un segment qui depasse tsSegmentMax.
var errSegmentTropGros = errors.New("direct continu : segment trop gros")

// caseTS : un segment du damier et ses demandes au relais.
type caseTS struct {
	adresse string
	ctx     context.Context
	annuler context.CancelFunc
	fini    chan struct{} // ferme a la premiere copie complete, ou quand toutes les demandes ont echoue

	mu      sync.Mutex
	debut   time.Time // premiere demande ; zero tant que le segment attend son tour
	enCours int
	relance bool
	termine bool
	corps   []byte
	complet bool
}

// damierTS : la file des segments a ecrire, dans l'ordre de la playlist. Les relances, sauts
// et pertes sont journalises (origine, chaine) : ce sont les traces d'un fournisseur qui flanche.
type damierTS struct {
	relais  http.Handler
	journal *slog.Logger
	origine string // « xtream », « cast »
	chaine  string
	file    []*caseTS
	taches  sync.WaitGroup
}

// ajouter met un segment en file ; il est demande des qu'une place se libere (lancer).
func (d *damierTS) ajouter(ctx context.Context, adresse string) {
	cctx, annuler := context.WithCancel(ctx)
	d.file = append(d.file, &caseTS{adresse: adresse, ctx: cctx, annuler: annuler, fini: make(chan struct{})})
	d.lancer()
}

// lancer demande les tsParallele premiers segments de la file qui ne le sont pas encore.
func (d *damierTS) lancer() {
	for _, c := range d.file[:min(tsParallele, len(d.file))] {
		c.mu.Lock()
		neuf := c.debut.IsZero()
		c.mu.Unlock()
		if neuf {
			d.demander(c)
		}
	}
}

// demander lance une demande du segment au relais.
func (d *damierTS) demander(c *caseTS) {
	c.mu.Lock()
	if c.termine {
		c.mu.Unlock()
		return
	}
	if c.debut.IsZero() {
		c.debut = time.Now()
	}
	c.enCours++
	c.mu.Unlock()
	d.taches.Add(1)
	go func() {
		defer d.taches.Done()
		m := &memoireSegment{h: http.Header{}}
		d.relais.ServeHTTP(m, demandeRelais(c.ctx, c.adresse))
		corps, complet := m.resultat()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.enCours--
		if c.termine {
			return
		}
		if complet && c.ctx.Err() == nil {
			c.corps, c.complet = corps, true
		} else if c.enCours > 0 {
			return // l'autre demande peut encore aboutir
		}
		c.termine = true
		close(c.fini)
		c.annuler() // l'autre demande, s'il y en a une, n'a plus d'objet
	}()
}

// relancer redemande le segment une seule fois, s'il n'est pas encore arrive.
func (d *damierTS) relancer(c *caseTS, attente time.Duration) {
	c.mu.Lock()
	ok := !c.relance && !c.termine
	c.relance = true
	c.mu.Unlock()
	if ok {
		d.journal.Info(d.origine+" : segment redemande", "chaine", d.chaine, "attente_ms", attente.Milliseconds())
		d.demander(c)
	}
}

// pretApres : un segment complet attend derriere la tete.
func (d *damierTS) pretApres() bool {
	for _, c := range d.file[1:] {
		c.mu.Lock()
		pret := c.termine && c.complet
		c.mu.Unlock()
		if pret {
			return true
		}
	}
	return false
}

// retirerTete enleve la tete de la file et fait demander le segment suivant.
func (d *damierTS) retirerTete() {
	d.file[0].annuler()
	d.file[0] = nil
	d.file = d.file[1:]
	d.lancer()
}

// avancer ecrit, dans l'ordre, les segments qui arrivent pendant au plus `duree`, en bourrant
// la box pendant les attentes. Elle rend la main plus tot si la file est vide (le direct n'a
// rien publie de nouveau) ; l'appelant attend alors la playlist suivante.
func (d *damierTS) avancer(ctx context.Context, duree time.Duration, b *bourreur, ecrire func([]byte) error) error {
	fin := time.Now().Add(duree)
	tic := time.NewTicker(tsSurveillance)
	defer tic.Stop()
	for len(d.file) > 0 {
		tete := d.file[0]
		select {
		case <-tete.fini:
			d.retirerTete()
			if !tete.complet {
				d.journal.Warn(d.origine+" : segment perdu", "chaine", d.chaine)
				continue
			}
			if err := ecrire(tete.corps); err != nil {
				return err
			}
			continue
		case <-ctx.Done():
			return ctx.Err()
		case <-tic.C:
		}
		if err := b.bourrerSiMuet(); err != nil {
			return err
		}
		tete.mu.Lock()
		attente := time.Since(tete.debut)
		tete.mu.Unlock()
		if attente >= tsRelance {
			d.relancer(tete, attente)
		}
		if attente >= tsAbandon && d.pretApres() {
			d.journal.Warn(d.origine+" : segment saute", "chaine", d.chaine, "attente_ms", attente.Milliseconds())
			d.retirerTete()
			continue
		}
		if time.Now().After(fin) {
			return nil
		}
	}
	return b.attendre(ctx, time.Until(fin))
}

// fermer annule toutes les demandes et attend qu'elles aient rendu la main au relais.
func (d *damierTS) fermer() {
	for _, c := range d.file {
		c.annuler()
	}
	d.file = nil
	d.taches.Wait()
}

// memoireSegment : ResponseWriter qui garde un segment du relais en memoire, borne a tsSegmentMax.
type memoireSegment struct {
	h      http.Header
	statut int
	corps  []byte
	trop   bool
}

func (m *memoireSegment) Header() http.Header { return m.h }
func (m *memoireSegment) WriteHeader(c int)   { m.statut = c }
func (m *memoireSegment) Write(b []byte) (int, error) {
	if m.statut == 0 {
		m.statut = http.StatusOK
	}
	if len(m.corps)+len(b) > tsSegmentMax {
		m.trop = true
		return 0, errSegmentTropGros // le relais arrete de copier ; le segment est ecarte
	}
	m.corps = append(m.corps, b...)
	return len(b), nil
}

// resultat rend le corps et dit s'il est complet : 200, non vide, et de la taille annoncee
// quand le relais l'annonce (un segment coupe en plein milieu par le fournisseur arrive
// en 200 mais plus court).
func (m *memoireSegment) resultat() ([]byte, bool) {
	if m.statut != http.StatusOK || m.trop || len(m.corps) == 0 {
		return nil, false
	}
	if v := m.h.Get("Content-Length"); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n != len(m.corps) {
			return nil, false
		}
	}
	return m.corps, true
}

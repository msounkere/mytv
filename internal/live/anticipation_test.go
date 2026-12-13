package live

import (
	"context"
	"io"
	"mytv/internal/config"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mytv/internal/domain"
)

// amontAnticipation : playlist de 5 segments (s1..s5) ; chaque segment compte ses
// telechargements et le maximum de telechargements simultanes ; `porte`, si non nil,
// retient les segments jusqu'a sa fermeture ; `statut` impose un code de reponse.
type amontAnticipation struct {
	mu          sync.Mutex
	hits        map[string]int
	enCours     int
	maxSimultan int
	porte       chan struct{}
	statut      atomic.Int32
}

func (a *amontAnticipation) handler() http.Handler {
	a.hits = map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/live/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			a.segment(w, r)
			return
		}
		io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\ns1.ts\n#EXTINF:10,\ns2.ts\n#EXTINF:10,\ns3.ts\n#EXTINF:10,\ns4.ts\n#EXTINF:10,\ns5.ts\n")
	})
	return mux
}

func (a *amontAnticipation) segment(w http.ResponseWriter, r *http.Request) {
	nom := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	a.mu.Lock()
	a.hits[nom]++
	a.enCours++
	a.maxSimultan = max(a.maxSimultan, a.enCours)
	porte := a.porte
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.enCours--; a.mu.Unlock() }()
	if porte != nil {
		select {
		case <-porte:
		case <-r.Context().Done():
			return
		}
	}
	if s := a.statut.Load(); s != 0 {
		w.WriteHeader(int(s))
		return
	}
	corps := "TS-" + nom
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Content-Length", strconv.Itoa(len(corps)))
	io.WriteString(w, corps)
}

func (a *amontAnticipation) nb(nom string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hits[nom]
}

func avecAnticipation(o *Options) {
	o.Live.Anticipation.Desactivee = false
	o.Live.Anticipation.Simultanes = 2
}

func attendreAnticip(t *testing.T, quoi string, cond func() bool) {
	t.Helper()
	limite := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(limite) {
			t.Fatalf("delai depasse : %s", quoi)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// La playlist servie lance le telechargement des segments recents (deux a la fois au plus) ;
// le lecteur les recoit ensuite du cache, sans nouvelle requete au fournisseur ; le bail de
// la lecture est renouvele pour chacun.
func TestAnticipationSegmentsRecentsServisDuCache(t *testing.T) {
	a := &amontAnticipation{}
	b := nouveauBanc(t, a.handler(), avecAnticipation)
	segs := chaineSeg(t, b, "100")
	if len(segs) != 5 {
		t.Fatalf("segments : %v", segs)
	}
	attendreAnticip(t, "s3 et s4 anticipes", func() bool { return a.nb("s3.ts") == 1 && a.nb("s4.ts") == 1 })
	attendreAnticip(t, "anticipations terminees", func() bool { n, _ := b.relais.segments.taille(); return n == 2 })
	if a.nb("s5.ts") != 0 || a.nb("s1.ts") != 0 {
		t.Errorf("deux a la fois au plus, les plus anciens jamais : s1=%d s5=%d", a.nb("s1.ts"), a.nb("s5.ts"))
	}
	rec := b.segment(segs[2], "s1")
	if rec.Code != 200 || rec.Header().Get("X-Relais") != "cache" || a.nb("s3.ts") != 1 {
		t.Fatalf("s3 du cache : %d %q (amont %d)", rec.Code, rec.Header().Get("X-Relais"), a.nb("s3.ts"))
	}
	// La playlist suivante complete : s5.
	chaineSeg(t, b, "100")
	attendreAnticip(t, "s5 anticipe", func() bool { return a.nb("s5.ts") == 1 })
	if a.nb("s3.ts") != 1 || a.nb("s4.ts") != 1 {
		t.Error("un segment deja en cache ne doit pas etre retelecharge")
	}
	if bl := b.baux.baux["s1"]; bl == nil || bl.renouvele.Load() < 3 {
		t.Errorf("le bail doit etre renouvele a chaque telechargement anticipe")
	}
}

// Un segment demande pendant son anticipation l'attend : un seul telechargement chez le
// fournisseur. Jamais plus de deux segments a la fois, lecteur compris.
func TestAnticipationAttendueSansDoubleTelechargement(t *testing.T) {
	a := &amontAnticipation{porte: make(chan struct{})}
	b := nouveauBanc(t, a.handler(), avecAnticipation)
	segs := chaineSeg(t, b, "100")
	attendreAnticip(t, "deux anticipations en vol", func() bool { return a.nb("s3.ts") == 1 && a.nb("s4.ts") == 1 })
	fin := make(chan *http.Response, 1)
	go func() { fin <- b.segment(segs[3], "s1").Result() }()
	time.Sleep(50 * time.Millisecond)
	close(a.porte)
	rep := <-fin
	if rep.StatusCode != 200 || rep.Header.Get("X-Relais") != "anticipe" {
		t.Fatalf("s4 attendu de l'anticipation : %d %q", rep.StatusCode, rep.Header.Get("X-Relais"))
	}
	if a.nb("s4.ts") != 1 {
		t.Errorf("s4 telecharge %d fois", a.nb("s4.ts"))
	}
	if a.maxSimultan > 2 {
		t.Errorf("%d segments simultanes chez le fournisseur (2 au plus)", a.maxSimultan)
	}
}

// Un refus du fournisseur pendant une anticipation ramene la chaine a un seul telechargement
// a la fois, pour reculAnticipation.
func TestAnticipationRefuseeRevientAUnSeul(t *testing.T) {
	a := &amontAnticipation{}
	a.statut.Store(http.StatusProxyAuthRequired) // « place occupee »
	b := nouveauBanc(t, a.handler(), avecAnticipation)
	chaineSeg(t, b, "100")
	attendreAnticip(t, "repli sur un seul telechargement", func() bool {
		b.relais.ant.mu.Lock()
		defer b.relais.ant.mu.Unlock()
		return b.relais.simultanes("100") == 1
	})
	a.statut.Store(0)
	b.decalage.Store(int64(reculAnticipation + time.Second))
	b.relais.ant.mu.Lock()
	n := b.relais.simultanes("100")
	b.relais.ant.mu.Unlock()
	if n != 2 {
		t.Errorf("apres %s, deux a la fois de nouveau : %d", reculAnticipation, n)
	}
}

// bailPerdu : un bail qui n'a plus sa place (rendue ou expiree).
type bailPerdu struct{ bailFactice }

func (*bailPerdu) Actif() bool { return false }

type bauxPerdus struct{}

func (bauxPerdus) Acquerir(context.Context, string, string, string) (domain.Bail, error) {
	return &bailPerdu{}, nil
}

// Une lecture qui n'a plus sa place ne fait rien telecharger d'avance.
func TestAnticipationSansPlaceNeTelechargeRien(t *testing.T) {
	a := &amontAnticipation{}
	b := nouveauBanc(t, a.handler(), func(o *Options) { avecAnticipation(o); o.Baux = bauxPerdus{} })
	chaineSeg(t, b, "100")
	time.Sleep(100 * time.Millisecond)
	for _, s := range []string{"s1.ts", "s2.ts", "s3.ts", "s4.ts", "s5.ts"} {
		if a.nb(s) != 0 {
			t.Errorf("%s telecharge sans place", s)
		}
	}
}

// Changer de chaine ou quitter la lecture annule les anticipations en vol de l'ancienne
// chaine : l'abonnement n'a qu'une connexion, le fournisseur ne doit pas voir deux chaines.
func TestAnticipationAnnuleeAuZappingEtEnFin(t *testing.T) {
	a := &amontAnticipation{porte: make(chan struct{})}
	defer close(a.porte)
	b := nouveauBanc(t, a.handler(), func(o *Options) {
		avecAnticipation(o)
		o.Reseau.DelaiSegment = config.Duree(30 * time.Second) // seule l'annulation peut les arreter
	})
	enVol := func() int {
		b.relais.ant.mu.Lock()
		defer b.relais.ant.mu.Unlock()
		return len(b.relais.ant.enVol)
	}
	chaineSeg(t, b, "100")
	attendreAnticip(t, "deux anticipations en vol sur 100", func() bool { return enVol() == 2 })
	b.relais.zapper(context.Background(), "200")
	attendreAnticip(t, "anticipations de 100 annulees", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return enVol() == 0 && a.enCours == 0
	})
	if n, _ := b.relais.segments.taille(); n != 0 {
		t.Errorf("un segment annule ne doit pas entrer en cache (%d)", n)
	}

	chaineSeg(t, b, "100")
	attendreAnticip(t, "nouvelles anticipations sur 100", func() bool { return enVol() == 2 })
	b.relais.zapper(context.Background(), "100") // meme chaine : rien n'est annule
	time.Sleep(30 * time.Millisecond)
	if enVol() != 2 {
		t.Fatalf("rester sur la chaine ne doit pas annuler ses anticipations")
	}
	b.relais.FinDeLecture("s1", "100")
	attendreAnticip(t, "anticipations annulees en fin de lecture", func() bool { return enVol() == 0 })
}

package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mytv/internal/domain"
)

// relaisDirectFaux : un direct dont la fenetre de 5 segments avance d'un cran a chaque playlist,
// qui exige une session (comme le vrai relais) et note les fins de lecture.
type relaisDirectFaux struct {
	mu       sync.Mutex
	auth     func(*http.Request) (string, bool)
	appels   int
	occupe   bool
	fige     bool          // la fenetre n'avance plus (le fournisseur tarde a publier)
	bloque   chan struct{} // non nil : la playlist ne repond pas avant sa fermeture (ou l'abandon)
	fins     []string
	sessions map[string]bool
	journal  journalTS // journal de l'API (relances, sauts, pertes du damier)
	// bloquerSeg : par segment (« s104 »), nombre de PREMIERES demandes qui envoient un debut
	// de segment puis plus rien (fournisseur bloque en plein milieu) jusqu'a leur abandon.
	bloquerSeg map[string]int
	essaisSeg  map[string]int
	enVolSeg   int
	picSeg     int // plus grand nombre de segments demandes en meme temps
}

func (r *relaisDirectFaux) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s, ok := r.auth(req)
	if !ok {
		http.Error(w, "session requise", http.StatusUnauthorized)
		return
	}
	if b := r.bloque; b != nil && strings.HasSuffix(req.URL.Path, ".m3u8") {
		select {
		case <-b:
		case <-req.Context().Done():
			return
		}
	}
	if !strings.HasSuffix(req.URL.Path, ".m3u8") {
		r.servirSegment(w, req, s)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[s] = true
	{
		if r.occupe {
			w.Header().Set("Retry-After", "15")
			http.Error(w, "occupe", http.StatusServiceUnavailable)
			return
		}
		if !r.fige || r.appels == 0 {
			r.appels++
		}
		seq := 100 + r.appels
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", seq)
		for i := 0; i < 5; i++ {
			fmt.Fprintf(w, "#EXTINF:1,\n/api/v1/live/100/seg/s%d\n", seq+i)
		}
		return
	}
}

func (r *relaisDirectFaux) servirSegment(w http.ResponseWriter, req *http.Request, session string) {
	_, nom, _ := strings.Cut(req.URL.Path, "/seg/")
	corps := fmt.Sprintf("SEG%s;", strings.TrimPrefix(nom, "s"))
	r.mu.Lock()
	r.sessions[session] = true
	if r.essaisSeg == nil {
		r.essaisSeg = map[string]int{}
	}
	r.essaisSeg[nom]++
	bloque := r.essaisSeg[nom] <= r.bloquerSeg[nom]
	r.enVolSeg++
	r.picSeg = max(r.picSeg, r.enVolSeg)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.enVolSeg--
		r.mu.Unlock()
	}()
	// Comme le vrai relais : la taille est annoncee, le corps suit.
	w.Header().Set("Content-Length", strconv.Itoa(len(corps)))
	if bloque {
		_, _ = io.WriteString(w, corps[:3])
		<-req.Context().Done()
		return
	}
	_, _ = io.WriteString(w, corps)
}

// journalTS : journal partage entre le gestionnaire (qui ecrit) et le test (qui lit).
type journalTS struct {
	mu sync.Mutex
	b  strings.Builder
}

func (j *journalTS) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.b.Write(p)
}

func (j *journalTS) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.b.String()
}

func (r *relaisDirectFaux) FinDeLecture(session, chaine string) {
	r.mu.Lock()
	r.fins = append(r.fins, chaine)
	r.mu.Unlock()
}

func nouveauBancTS(t *testing.T) (*bancXtream, *relaisDirectFaux) {
	rel := &relaisDirectFaux{sessions: map[string]bool{}}
	l := &lectureNative{}
	var st *stockageFaux
	b := nouveauBanc(t, func(o *Options) {
		st = o.Stockage.(*stockageFaux)
		o.Export = catalogueFaux{st: st}
		o.Lecture = l
		o.Live = rel
		o.FinLive = rel
		o.Journal = slog.New(slog.NewTextHandler(&rel.journal, nil))
	})
	rel.auth = b.svc.AuthentifierLecture
	st.chaines = []domain.Chaine{{ID: "a:100", FournisseurID: "a", Numero: "100", Nom: "FR - TF1", CategorieID: "10"}}
	if _, err := b.svc.CreerUtilisateur(context.Background(), "formuler", mdp, false); err != nil {
		t.Fatal(err)
	}
	return &bancXtream{banc: b, x: b.api.HandlerXtream(cfgXtream), lecture: l}, rel
}

// Le direct en « .ts » : un flux continu, segments dans l'ordre sans doublon ni trou, demarre a
// deux segments du bord du direct, au nom de la session de la box ; la place est rendue quand
// la box coupe.
func TestXtreamDirectTSContinu(t *testing.T) {
	b, rel := nouveauBancTS(t)
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	ctx, couper := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/live/"+cheminIdent+"/100.ts", nil)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("%d %q", rep.StatusCode, rep.Header.Get("Content-Type"))
	}
	lu := bufio.NewReader(rep.Body)
	var segs []string
	limite := time.Now().Add(10 * time.Second)
	for len(segs) < 7 && time.Now().Before(limite) {
		s, err := lu.ReadString(';')
		if err != nil {
			break
		}
		// Des paquets nuls (bourrage) peuvent preceder un segment : seul « SEGn » compte.
		if i := strings.Index(s, "SEG"); i >= 0 {
			segs = append(segs, strings.TrimSuffix(s[i:], ";"))
		}
	}
	couper()
	rep.Body.Close()
	if len(segs) < 7 {
		t.Fatalf("segments recus : %v", segs)
	}
	// Premiere playlist : sequences 101..105 ; depart a 3 segments du bord -> 103.
	if segs[0] != "SEG103" {
		t.Errorf("premier segment %s, attendu SEG103 (trois segments derriere le direct)", segs[0])
	}
	for i := 1; i < len(segs); i++ {
		var a, b int
		fmt.Sscanf(segs[i-1], "SEG%d", &a)
		fmt.Sscanf(segs[i], "SEG%d", &b)
		if b != a+1 {
			t.Errorf("ordre rompu : %v", segs)
			break
		}
	}
	attendreQue(t, func() bool { rel.mu.Lock(); defer rel.mu.Unlock(); return len(rel.fins) == 1 }, "place rendue au depart de la box")
	if len(rel.sessions) != 1 {
		t.Errorf("sessions vues par le relais : %v", rel.sessions)
	}
}

// Place prise chez le fournisseur avant le premier octet : la box recoit le vrai statut.
func TestXtreamDirectTSOccupe(t *testing.T) {
	b, rel := nouveauBancTS(t)
	rel.occupe = true
	w := b.get("/live/" + cheminIdent + "/100.ts")
	if w.Code != 503 || w.Header().Get("Retry-After") != "15" {
		t.Errorf("%d %q", w.Code, w.Header().Get("Retry-After"))
	}
}

func attendreQue(t *testing.T, f func() bool, quoi string) {
	t.Helper()
	for fin := time.Now().Add(5 * time.Second); time.Now().Before(fin); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Errorf("delai depasse : %s", quoi)
}

// Le fournisseur tarde a publier : la box recoit des paquets nuls (188 octets, PID 0x1FFF) chaque
// seconde au lieu d'un flux muet qu'elle abandonnait (image figee puis reconnexion, 22/11).
func TestXtreamDirectTSBourrageQuandLeDirectTarde(t *testing.T) {
	b, rel := nouveauBancTS(t)
	rel.fige = true
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	ctx, couper := context.WithCancel(context.Background())
	defer couper()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/live/"+cheminIdent+"/100.ts", nil)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Body.Close()
	lu := bufio.NewReader(rep.Body)
	// Les segments de depart (103..105), puis rien de nouveau : du bourrage.
	for i := 0; i < 3; i++ {
		if _, err := lu.ReadString(';'); err != nil {
			t.Fatal(err)
		}
	}
	nul := make([]byte, 188)
	debut := time.Now()
	for n := 0; n < 2; n++ {
		if _, err := io.ReadFull(lu, nul); err != nil {
			t.Fatalf("bourrage %d : %v", n, err)
		}
		if nul[0] != 0x47 || nul[1] != 0x1F || nul[2] != 0xFF || nul[187] != 0xFF {
			t.Fatalf("paquet nul mal forme : % x", nul[:8])
		}
	}
	if d := time.Since(debut); d > 4*time.Second {
		t.Errorf("deux paquets nuls en %s : attendu environ un par seconde", d)
	}
}

// Le delai d'ecriture du serveur (api.delai_ecriture) ne coupe plus le flux sans fin : la box
// etait deconnectee net toutes les 30 s (22/11). Serveur a 1 s de delai, flux lu 3 s.
func TestXtreamDirectTSSurvitAuDelaiDEcritureDuServeur(t *testing.T) {
	b, _ := nouveauBancTS(t)
	srv := httptest.NewUnstartedServer(b.x)
	srv.Config.WriteTimeout = time.Second
	srv.Start()
	defer srv.Close()
	ctx, couper := context.WithCancel(context.Background())
	defer couper()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/live/"+cheminIdent+"/100.ts", nil)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Body.Close()
	lu := bufio.NewReader(rep.Body)
	debut := time.Now()
	n := 0
	for time.Since(debut) < 3*time.Second {
		if _, err := lu.ReadString(';'); err != nil {
			t.Fatalf("flux coupe apres %s (%d segments) : %v", time.Since(debut), n, err)
		}
		n++
	}
}

// US-48 : le moteur du flux continu est partage avec les televiseurs DLNA ; un HEAD sur le .ts
// d'une box repond donc aussi les en-tetes du flux sans rien demander au relais (ni place prise,
// ni fin de lecture signalee).
func TestXtreamDirectTSHEADSansRelais(t *testing.T) {
	b, rel := nouveauBancTS(t)
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	rep, err := http.Head(srv.URL + "/live/" + cheminIdent + "/100.ts")
	if err != nil {
		t.Fatal(err)
	}
	rep.Body.Close()
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "video/mp2t" {
		t.Errorf("%d %q", rep.StatusCode, rep.Header.Get("Content-Type"))
	}
	rel.mu.Lock()
	defer rel.mu.Unlock()
	if rel.appels != 0 || len(rel.sessions) != 0 || len(rel.fins) != 0 {
		t.Errorf("relais sollicite : %d playlists, sessions %v, fins %v", rel.appels, rel.sessions, rel.fins)
	}
}

// La box ouvre une autre chaine (ou se reconnecte) avant d'avoir ferme le flux en cours : le
// premier est arrete et sa place rendue AVANT que le second ne demande quoi que ce soit, pour
// ne jamais tenir deux directs sur l'unique connexion du fournisseur.
func TestXtreamDirectTSUnSeulParSession(t *testing.T) {
	b, rel := nouveauBancTS(t)
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	ouvrir := func() *http.Response {
		rep, err := http.Get(srv.URL + "/live/" + cheminIdent + "/100.ts")
		if err != nil || rep.StatusCode != 200 {
			t.Fatalf("%v %v", err, rep)
		}
		return rep
	}
	premier := ouvrir()
	defer premier.Body.Close()
	lu := bufio.NewReader(premier.Body)
	if _, err := lu.ReadString(';'); err != nil {
		t.Fatal(err)
	}
	second := ouvrir()
	defer second.Body.Close()
	// Le premier flux se termine (fin de corps) sans que la box ne coupe.
	fini := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, lu); fini <- err }()
	select {
	case <-fini:
	case <-time.After(5 * time.Second):
		t.Fatal("le premier flux tourne toujours")
	}
	attendreQue(t, func() bool { rel.mu.Lock(); defer rel.mu.Unlock(); return len(rel.fins) >= 1 }, "place du premier rendue")
	if _, err := bufio.NewReader(second.Body).ReadString(';'); err != nil {
		t.Fatalf("le second flux ne joue pas : %v", err)
	}
}

// Le fournisseur ne repond pas : la box recoit un 503 net AVANT son propre abandon (~15 s),
// au lieu d'une attente muette.
func TestXtreamDirectTSDemarrageBorne(t *testing.T) {
	ancien := tsDemarrageMax
	tsDemarrageMax = 300 * time.Millisecond
	defer func() { tsDemarrageMax = ancien }()
	b, rel := nouveauBancTS(t)
	rel.bloque = make(chan struct{})
	defer close(rel.bloque)
	debut := time.Now()
	w := b.get("/live/" + cheminIdent + "/100.ts")
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Retry-After"))
	}
	if d := time.Since(debut); d > 3*time.Second {
		t.Errorf("reponse apres %v", d)
	}
}

// lireSegmentsTS lit le flux de la box jusqu'a n segments (ou le delai), en ignorant le bourrage.
func lireSegmentsTS(t *testing.T, srv *httptest.Server, n int, delai time.Duration) []string {
	t.Helper()
	ctx, couper := context.WithTimeout(context.Background(), delai) // coupe aussi une lecture en cours
	defer couper()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/live/"+cheminIdent+"/100.ts", nil)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Body.Close()
	lu := bufio.NewReader(rep.Body)
	var segs []string
	for len(segs) < n {
		s, err := lu.ReadString(';')
		if err != nil {
			break
		}
		if i := strings.Index(s, "SEG"); i >= 0 {
			segs = append(segs, strings.TrimSuffix(s[i:], ";"))
		}
	}
	return segs
}

// reglerDamier raccourcit les delais du damier pour le test.
func reglerDamier(t *testing.T, relance, abandon time.Duration) {
	t.Helper()
	r, a, s := tsRelance, tsAbandon, tsSurveillance
	tsRelance, tsAbandon, tsSurveillance = relance, abandon, 20*time.Millisecond
	t.Cleanup(func() { tsRelance, tsAbandon, tsSurveillance = r, a, s })
}

// 19/12 22:54 : un segment arrete en plein milieu chez le fournisseur, deux fois de suite, figeait
// la box jusqu'a la reconnexion. La seconde demande (une connexion neuve) le recupere : la box
// recoit TOUS les segments, dans l'ordre, et rien d'un segment incomplet.
func TestXtreamDirectTSSegmentBloqueRedemande(t *testing.T) {
	reglerDamier(t, 200*time.Millisecond, time.Hour)
	b, rel := nouveauBancTS(t)
	rel.bloquerSeg = map[string]int{"s104": 1}
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	segs := lireSegmentsTS(t, srv, 4, 10*time.Second)
	if strings.Join(segs, ",") != "SEG103,SEG104,SEG105,SEG106" {
		t.Fatalf("segments recus : %v (attendu 103 a 106, 104 recupere par la seconde demande)", segs)
	}
	rel.mu.Lock()
	defer rel.mu.Unlock()
	if rel.essaisSeg["s104"] != 2 {
		t.Errorf("%d demandes de s104, attendu 2", rel.essaisSeg["s104"])
	}
	if j := rel.journal.String(); strings.Count(j, "segment redemande") != 1 || strings.Contains(j, "segment saute") {
		t.Errorf("journal : %s", j)
	}
}

// Un segment que les deux demandes n'obtiennent pas est saute des qu'un suivant est pret : la box
// perd ce segment au lieu de rester figee.
func TestXtreamDirectTSSegmentPerduSaute(t *testing.T) {
	reglerDamier(t, 100*time.Millisecond, 400*time.Millisecond)
	b, rel := nouveauBancTS(t)
	rel.bloquerSeg = map[string]int{"s104": 2}
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	debut := time.Now()
	segs := lireSegmentsTS(t, srv, 3, 10*time.Second)
	if strings.Join(segs, ",") != "SEG103,SEG105,SEG106" {
		t.Fatalf("segments recus : %v (attendu 104 saute)", segs)
	}
	if d := time.Since(debut); d > 3*time.Second {
		t.Errorf("saut en %s : attendu peu apres le delai d'abandon", d)
	}
	if j := rel.journal.String(); !strings.Contains(j, "segment saute") || !strings.Contains(j, "chaine=100") {
		t.Errorf("le saut n'est pas journalise : %s", j)
	}
}

// Les segments sont demandes en parallele, mais jamais plus de tsParallele a la fois (plus une
// seconde demande pour la tete) : chaque demande occupe une connexion chez le fournisseur.
func TestXtreamDirectTSParalleleBorne(t *testing.T) {
	reglerDamier(t, 150*time.Millisecond, 300*time.Millisecond)
	b, rel := nouveauBancTS(t)
	rel.bloquerSeg = map[string]int{"s103": 2, "s104": 2, "s105": 2}
	srv := httptest.NewServer(b.x)
	defer srv.Close()
	// Rien n'aboutit (le vrai relais abandonne au bout de reseau.delai_segment) : la box ne recoit
	// que du bourrage pendant les trois secondes de lecture.
	if segs := lireSegmentsTS(t, srv, 1, 3*time.Second); len(segs) != 0 {
		t.Fatalf("segments recus : %v", segs)
	}
	rel.mu.Lock()
	defer rel.mu.Unlock()
	if rel.picSeg < 2 || rel.picSeg > tsParallele+1 {
		t.Errorf("%d segments demandes en meme temps, attendu entre 2 et %d", rel.picSeg, tsParallele+1)
	}
}

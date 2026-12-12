package remux

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mytv/internal/domain"
)

// ---------------------------------------------------------------- decision

// CA2 : le choix direct / remux / audio converti se lit sur une table.
func TestDeciderTable(t *testing.T) {
	cas := []struct {
		nom  string
		s    domain.Sonde
		mode domain.Mode
	}{
		{"mp4 h264 aac", domain.Sonde{Conteneur: "mov,mp4,m4a,3gp,3g2,mj2", CodecVideo: "h264", CodecAudio: "aac"}, domain.ModeDirect},
		{"mp4 sans audio", domain.Sonde{Conteneur: "mov,mp4,m4a,3gp,3g2,mj2", CodecVideo: "h264"}, domain.ModeDirect},
		{"mkv h264 aac", domain.Sonde{Conteneur: "matroska,webm", CodecVideo: "h264", CodecAudio: "aac"}, domain.ModeRemux},
		{"avi h264 mp3", domain.Sonde{Conteneur: "avi", CodecVideo: "h264", CodecAudio: "mp3"}, domain.ModeRemux},
		{"mkv h264 eac3", domain.Sonde{Conteneur: "matroska,webm", CodecVideo: "h264", CodecAudio: "eac3"}, domain.ModeAudioConverti},
		{"mp4 h264 ac3", domain.Sonde{Conteneur: "mov,mp4", CodecVideo: "h264", CodecAudio: "ac3"}, domain.ModeAudioConverti},
		{"mkv h264 dts majuscules", domain.Sonde{Conteneur: "Matroska,WebM", CodecVideo: "H264", CodecAudio: "DTS"}, domain.ModeAudioConverti},
		{"mkv hevc eac3", domain.Sonde{Conteneur: "matroska,webm", CodecVideo: "hevc", CodecAudio: "eac3"}, ""},
		{"mp4 hevc aac", domain.Sonde{Conteneur: "mov,mp4", CodecVideo: "hevc", CodecAudio: "aac"}, ""},
		{"rien", domain.Sonde{Conteneur: "mpegts"}, ""},
		{"audio seul aac", domain.Sonde{Conteneur: "mov,mp4", CodecAudio: "aac"}, domain.ModeDirect},
	}
	for _, c := range cas {
		t.Run(c.nom, func(t *testing.T) {
			d, err := Decider(&c.s)
			if (c.mode == "") != errors.Is(err, domain.ErrNonLisible) {
				t.Errorf("erreur = %v, mode attendu %q", err, c.mode)
			}
			if d.Mode != c.mode {
				t.Errorf("mode %q, attendu %q (%s)", d.Mode, c.mode, d.Raison)
			}
			if d.Raison == "" {
				t.Error("raison vide")
			}
		})
	}
	if _, err := Decider(nil); !errors.Is(err, domain.ErrNonLisible) {
		t.Errorf("sonde nil : %v", err)
	}
}

// ---------------------------------------------------------------- arguments

func tache() domain.TacheRemux {
	return domain.TacheRemux{Source: sourceOctets("contenu-du-film"), Mode: domain.ModeRemux}
}

func contient(a []string, suite ...string) bool {
	for i := 0; i+len(suite) <= len(a); i++ {
		ok := true
		for j := range suite {
			if a[i+j] != suite[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// CA3 : mp4 fragmente, flux copies ; l'audio n'est re-encode que dans son mode.
func TestArgumentsSelonLeMode(t *testing.T) {
	a, err := Arguments(tache(), urlLocaleTest)
	if err != nil {
		t.Fatal(err)
	}
	for _, suite := range [][]string{{"-c:v", "copy"}, {"-c:a", "copy"}, {"-f", "mp4", "pipe:1"},
		{"-i", urlLocaleTest}, {"-protocol_whitelist", "http,tcp"}} {
		if !contient(a, suite...) {
			t.Errorf("%v absent de %v", suite, a)
		}
	}
	if contient(a, "-ss") {
		t.Error("-ss present sans position")
	}
	tc := tache()
	tc.Mode = domain.ModeAudioConverti
	tc.Debut = 90*time.Minute + 1500*time.Millisecond
	a, err = Arguments(tc, urlLocaleTest)
	if err != nil {
		t.Fatal(err)
	}
	if !contient(a, "-c:a", "aac") || !contient(a, "-ss", "5401.500") {
		t.Errorf("audio converti / seek : %v", a)
	}
	// -ss doit preceder -i (saut sur l'entree).
	var iss, ii int
	for i, x := range a {
		switch x {
		case "-ss":
			iss = i
		case "-i":
			ii = i
		}
	}
	if iss > ii {
		t.Errorf("-ss apres -i : %v", a)
	}
}

// US-38 CA2 : un film en mode economie est reencode a la cible, quel que soit le mode decide (un
// mp4 H.264 « direct » compris) ; jamais de copie video ni d'etiquette hvc1 ; entree locale, sortie
// mp4 fragmente, saut par -ss avant -i ; cible hors bornes refusee.
func TestCA2_ArgumentsEcoFilm(t *testing.T) {
	c := CibleEco{Hauteur: 480, DebitKbps: 1200}
	for _, mode := range []domain.Mode{domain.ModeDirect, domain.ModeRemux, domain.ModeAudioConverti} {
		tc := domain.TacheRemux{Source: sourceOctets("x"), Mode: mode, Debut: 90 * time.Second, HEVC: true}
		a, err := ArgumentsEco(tc, urlLocaleTest, c)
		if err != nil {
			t.Fatalf("%s : %v", mode, err)
		}
		for _, suite := range [][]string{{"-vf", "scale=-2:480"}, {"-b:v", "1200k"}, {"-maxrate", "1200k"}, {"-bufsize", "2400k"},
			{"-c:a", "aac", "-b:a", "96k", "-ac", "2"}, {"-i", urlLocaleTest}, {"-ss", "90.000", "-i"}, {"-f", "mp4", "pipe:1"}, {"-protocol_whitelist", "http,tcp"}} {
			if !contient(a, suite...) {
				t.Errorf("%s : %v absent de %v", mode, suite, a)
			}
		}
		if contient(a, "-c:v", "copy") || contient(a, "-tag:v", "hvc1") || contient(a, "-crf") {
			t.Errorf("%s : la video doit etre reencodee a la cible : %v", mode, a)
		}
	}
	if _, err := ArgumentsEco(tache(), urlLocaleTest, CibleEco{Hauteur: 100, DebitKbps: 1200}); !errors.Is(err, ErrArgumentRefuse) {
		t.Errorf("cible hors bornes : %v", err)
	}
	if _, err := ArgumentsEco(tache(), "http://fournisseur.example/movie/u/p/1.mkv", c); !errors.Is(err, ErrArgumentRefuse) {
		t.Errorf("entree non locale : %v", err)
	}
	l, _ := NouveauLanceur(Reglages{Ffmpeg: "ffmpeg", ProcessusMax: 1}, nil)
	if _, err := l.LancerEco(context.Background(), tache(), CibleEco{}); !errors.Is(err, ErrArgumentRefuse) || l.EnCours() != 0 {
		t.Errorf("LancerEco sans cible : %v (%d en cours)", err, l.EnCours())
	}
}

// US-17 CA1 : aucune adresse du fournisseur, aucun identifiant dans la ligne de commande,
// quoi que la tache contienne : la seule entree est l'adresse LOCALE a usage unique, la
// seule sortie pipe:1.
func TestCA1_ArgumentsSansURLNiIdentifiants(t *testing.T) {
	for _, mode := range []domain.Mode{domain.ModeRemux, domain.ModeAudioConverti} {
		for _, debut := range []time.Duration{0, 42 * time.Minute} {
			tc := domain.TacheRemux{Source: sourceOctets("x"), Mode: mode, Debut: debut}
			a, err := Arguments(tc, urlLocaleTest)
			if err != nil {
				t.Fatal(err)
			}
			for i, x := range a {
				if i > 0 && a[i-1] == "-i" {
					continue // l'adresse locale, verifiee ci-dessous
				}
				for _, interdit := range []string{"@", "fournisseur", "motdepasse", "movie/"} {
					if strings.Contains(x, interdit) {
						t.Errorf("argument %q contient %q (ligne : %v)", x, interdit, a)
					}
				}
			}
			// Une seule entree, et c'est l'adresse locale.
			n := 0
			for i, x := range a {
				if x == "-i" {
					n++
					if a[i+1] != urlLocaleTest {
						t.Errorf("entree = %q", a[i+1])
					}
				}
			}
			if n != 1 {
				t.Errorf("%d entrees : %v", n, a)
			}
		}
	}
}

// L'entree de ffmpeg ne peut etre QUE l'adresse locale a usage unique : jamais une adresse
// du fournisseur, un fichier ou un autre hote, meme si l'appelant se trompe.
func TestArgumentsRefusentUneEntreeNonLocale(t *testing.T) {
	for _, entree := range []string{"", "pipe:0", "http://fournisseur.example/movie/u/p/1.mkv", "http://127.0.0.1:80/abc/film",
		"http://127.0.0.1:1234/00112233445566778899aabbccddeeff/film -f lavfi", "file:///etc/passwd", "http://localhost:80/00112233445566778899aabbccddeeff/film"} {
		if _, err := Arguments(tache(), entree); !errors.Is(err, ErrArgumentRefuse) {
			t.Errorf("entree %q acceptee (erreur = %v)", entree, err)
		}
	}
}

const urlLocaleTest = "http://127.0.0.1:34567/00112233445566778899aabbccddeeff/film"

// CA5 : aucune valeur douteuse n'arrive jusqu'aux arguments.
func TestArgumentsRefusentLesEntreesDouteuses(t *testing.T) {
	mod := func(f func(*domain.TacheRemux)) domain.TacheRemux { tc := tache(); f(&tc); return tc }
	cas := map[string]domain.TacheRemux{
		"sans source":        mod(func(t *domain.TacheRemux) { t.Source = nil }),
		"position negative":  mod(func(t *domain.TacheRemux) { t.Debut = -time.Second }),
		"position delirante": mod(func(t *domain.TacheRemux) { t.Debut = 1000 * time.Hour }),
		"mode direct":        mod(func(t *domain.TacheRemux) { t.Mode = domain.ModeDirect }),
		"mode inconnu":       mod(func(t *domain.TacheRemux) { t.Mode = "x -f lavfi" }),
	}
	for nom, tc := range cas {
		if _, err := Arguments(tc, urlLocaleTest); !errors.Is(err, ErrArgumentRefuse) {
			t.Errorf("%s : erreur = %v, attendu ErrArgumentRefuse", nom, err)
		}
	}
}

// sourceOctets : une source en memoire (un « film » de ces octets), sur Range.
func sourceOctets(contenu string) domain.SourceOctets {
	return func(_ context.Context, depuis int64) (io.ReadCloser, error) {
		if depuis > int64(len(contenu)) {
			return nil, errors.New("hors fichier")
		}
		return io.NopCloser(strings.NewReader(contenu[depuis:])), nil
	}
}

// ---------------------------------------------------------------- sonde

const sortieMkv = `{"streams":[
 {"codec_type":"video","codec_name":"mjpeg"},
 {"codec_type":"video","codec_name":"h264","height":1080},
 {"codec_type":"audio","codec_name":"eac3"},
 {"codec_type":"audio","codec_name":"aac"},
 {"codec_type":"subtitle","codec_name":"subrip"}],
 "format":{"format_name":"matroska,webm","duration":"5487.200000"}}`

func TestAnalyserSondeIgnoreLesPochettes(t *testing.T) {
	s, err := AnalyserSonde([]byte(sortieMkv))
	if err != nil {
		t.Fatal(err)
	}
	if s.CodecVideo != "h264" || s.CodecAudio != "eac3" || s.Conteneur != "matroska,webm" {
		t.Errorf("sonde = %+v", s)
	}
	if s.Duree != 5487200*time.Millisecond {
		t.Errorf("duree = %v", s.Duree)
	}
	if _, err := AnalyserSonde([]byte("pas du json")); err == nil {
		t.Error("json invalide accepte")
	}
	if _, err := AnalyserSonde([]byte(`{"streams":[],"format":{}}`)); err == nil {
		t.Error("fichier sans flux accepte")
	}
}

// exeFaux double l'Executeur.
type exeFaux struct {
	mu        sync.Mutex
	executees [][]string
	sortie    string
	err       error
	bloque    chan struct{} // si non nil : Executer attend sa fermeture
	demarrer  func(ctx context.Context, nom string, args []string, entree io.ReadCloser) (domain.Processus, error)
}

func (e *exeFaux) Executer(ctx context.Context, nom string, args []string, max int) ([]byte, error) {
	e.mu.Lock()
	e.executees = append(e.executees, append([]string{nom}, args...))
	e.mu.Unlock()
	if e.bloque != nil {
		select {
		case <-e.bloque:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if e.err != nil {
		return nil, e.err
	}
	return []byte(e.sortie), nil
}

func (e *exeFaux) Demarrer(ctx context.Context, nom string, args []string, entree io.ReadCloser) (domain.Processus, error) {
	return e.demarrer(ctx, nom, args, entree)
}

func (e *exeFaux) appels() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.executees) }

type horlogeFixe struct {
	mu sync.Mutex
	t  time.Time
}

func (h *horlogeFixe) now() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.t }
func (h *horlogeFixe) avance(d time.Duration) {
	h.mu.Lock()
	h.t = h.t.Add(d)
	h.mu.Unlock()
}

const urlFilm = "iptva:1" // identifiant du film (cle du cache de sondes)

var srcVide = sourceOctets("peu importe")

// CA2 : la sonde est mise en cache pendant duree_sonde, puis refaite.
func TestSondeMiseEnCache(t *testing.T) {
	exe := &exeFaux{sortie: sortieMkv}
	h := &horlogeFixe{t: time.Unix(1000, 0)}
	s := NouveauSondeur(ReglagesSonde{Ffprobe: "ffprobe", Duree: time.Hour, Delai: time.Second, Max: 10}, exe, h.now)
	for i := 0; i < 3; i++ {
		r, err := s.Sonder(context.Background(), urlFilm, srcVide)
		if err != nil || r.CodecAudio != "eac3" {
			t.Fatalf("sonde %d : %v %+v", i, err, r)
		}
	}
	if exe.appels() != 1 {
		t.Errorf("ffprobe lance %d fois, attendu 1", exe.appels())
	}
	h.avance(59 * time.Minute)
	s.Sonder(context.Background(), urlFilm, srcVide)
	if exe.appels() != 1 {
		t.Errorf("sonde refaite avant l'expiration")
	}
	h.avance(2 * time.Minute)
	s.Sonder(context.Background(), urlFilm, srcVide)
	if exe.appels() != 2 {
		t.Errorf("sonde non refaite apres l'expiration : %d appels", exe.appels())
	}
	// Une autre URL est une autre sonde.
	s.Sonder(context.Background(), urlFilm+"x", srcVide)
	if exe.appels() != 3 {
		t.Errorf("appels = %d", exe.appels())
	}
}

// CA2 : N demandes simultanees = un seul ffprobe (une seule connexion fournisseur).
func TestSondeUneSeuleExecutionPourDesDemandesSimultanees(t *testing.T) {
	exe := &exeFaux{sortie: sortieMkv, bloque: make(chan struct{})}
	s := NouveauSondeur(ReglagesSonde{Ffprobe: "ffprobe", Duree: time.Hour, Delai: 5 * time.Second, Max: 10}, exe, nil)
	var wg sync.WaitGroup
	var echecs atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Sonder(context.Background(), urlFilm, srcVide); err != nil {
				echecs.Add(1)
			}
		}()
	}
	for exe.appels() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	close(exe.bloque)
	wg.Wait()
	if exe.appels() != 1 || echecs.Load() != 0 {
		t.Errorf("appels = %d, echecs = %d", exe.appels(), echecs.Load())
	}
}

func TestSondeAnnuleeParLeContexte(t *testing.T) {
	exe := &exeFaux{sortie: sortieMkv, bloque: make(chan struct{})}
	s := NouveauSondeur(ReglagesSonde{Ffprobe: "ffprobe", Duree: time.Hour, Delai: 5 * time.Second, Max: 10}, exe, nil)
	ctx, annule := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); annule() }()
	if _, err := s.Sonder(ctx, urlFilm, srcVide); !errors.Is(err, context.Canceled) {
		t.Errorf("erreur = %v", err)
	}
	// L'echec n'est pas mis en cache.
	exe.bloque = nil
	if _, err := s.Sonder(context.Background(), urlFilm, srcVide); err != nil {
		t.Errorf("sonde suivante : %v", err)
	}
}

func TestSondeDelaiMaximal(t *testing.T) {
	exe := &exeFaux{sortie: sortieMkv, bloque: make(chan struct{})}
	defer close(exe.bloque)
	s := NouveauSondeur(ReglagesSonde{Ffprobe: "ffprobe", Duree: time.Hour, Delai: 40 * time.Millisecond, Max: 10}, exe, nil)
	debut := time.Now()
	if _, err := s.Sonder(context.Background(), urlFilm, srcVide); err == nil {
		t.Fatal("pas d'erreur")
	}
	if time.Since(debut) > 2*time.Second {
		t.Error("delai_sonde non respecte")
	}
}

// Le cache est borne, et les echecs et refus ne contiennent pas l'URL.
func TestSondeCacheBorneEtErreursSansURL(t *testing.T) {
	exe := &exeFaux{sortie: sortieMkv}
	h := &horlogeFixe{t: time.Unix(1000, 0)}
	s := NouveauSondeur(ReglagesSonde{Ffprobe: "ffprobe", Duree: time.Hour, Max: 3}, exe, h.now)
	for i := 0; i < 10; i++ {
		h.avance(time.Second)
		if _, err := s.Sonder(context.Background(), urlFilm+strings.Repeat("x", i), srcVide); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.cache) != 3 {
		t.Errorf("cache a %d entrees, borne 3", len(s.cache))
	}
	// La plus recente est encore la.
	n := exe.appels()
	s.Sonder(context.Background(), urlFilm+strings.Repeat("x", 9), srcVide)
	if exe.appels() != n {
		t.Error("l'entree la plus recente a ete evincee")
	}
	if _, err := s.Sonder(context.Background(), "", srcVide); !errors.Is(err, ErrArgumentRefuse) {
		t.Errorf("identifiant vide : %v", err)
	}
	if _, err := s.Sonder(context.Background(), urlFilm, nil); !errors.Is(err, ErrArgumentRefuse) {
		t.Errorf("source absente : %v", err)
	}
	exe.err = errors.New("ffprobe : exit status 1")
	_, err := s.Sonder(context.Background(), urlFilm+"autre", srcVide)
	if err == nil || strings.Contains(err.Error(), "secret123") {
		t.Errorf("erreur = %v", err)
	}
}

// ---------------------------------------------------------------- lanceur

// procFaux est un processus qui vit jusqu'a Arreter.
type procFaux struct {
	arrete chan struct{}
	once   sync.Once
	nArret atomic.Int32
}

func nouveauProc() *procFaux              { return &procFaux{arrete: make(chan struct{})} }
func (p *procFaux) Sortie() io.ReadCloser { return io.NopCloser(strings.NewReader("")) }
func (p *procFaux) Arreter()              { p.nArret.Add(1); p.once.Do(func() { close(p.arrete) }) }
func (p *procFaux) Attendre() error       { <-p.arrete; return nil }

type usine struct {
	mu    sync.Mutex
	procs []*procFaux
	ctxs  []context.Context
	args  [][]string
}

func (u *usine) demarrer(ctx context.Context, nom string, args []string, _ io.ReadCloser) (domain.Processus, error) {
	p := nouveauProc()
	u.mu.Lock()
	u.procs = append(u.procs, p)
	u.ctxs = append(u.ctxs, ctx)
	u.args = append(u.args, args)
	u.mu.Unlock()
	go func() { // comme le vrai : l'annulation du contexte tue le processus
		select {
		case <-ctx.Done():
			p.Arreter()
		case <-p.arrete:
		}
	}()
	return p, nil
}

func (u *usine) nombre() int { u.mu.Lock(); defer u.mu.Unlock(); return len(u.procs) }

func attendre(t *testing.T, cond func() bool, quoi string) {
	t.Helper()
	fin := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(fin) {
			t.Fatalf("delai depasse : %s", quoi)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func lanceurDe(t *testing.T, max, file int, attente time.Duration) (*Lanceur, *usine) {
	u := &usine{}
	l, err := NouveauLanceur(Reglages{Ffmpeg: "ffmpeg", ProcessusMax: max, FileMax: file, AttenteFile: attente},
		&exeFaux{demarrer: u.demarrer})
	if err != nil {
		t.Fatal(err)
	}
	return l, u
}

// CA3 : jamais plus de processus_max processus ; la file est bornee ; un emplacement
// rendu fait avancer la file.
func TestLanceurRespecteProcessusMaxEtLaFile(t *testing.T) {
	l, u := lanceurDe(t, 2, 1, 2*time.Second)
	ctx := context.Background()
	p1, err := l.Lancer(ctx, tache())
	if err != nil {
		t.Fatal(err)
	}
	p2, err := l.Lancer(ctx, tache())
	if err != nil {
		t.Fatal(err)
	}
	// Troisieme : attend dans la file.
	type res struct {
		p   domain.Processus
		err error
	}
	c3 := make(chan res, 1)
	go func() { p, err := l.Lancer(ctx, tache()); c3 <- res{p, err} }()
	attendre(t, func() bool { return l.EnAttente() == 1 }, "troisieme en file")
	// Quatrieme : la file (1) est pleine, refus immediat.
	if _, err := l.Lancer(ctx, tache()); !errors.Is(err, ErrSaturation) {
		t.Fatalf("quatrieme : %v, attendu ErrSaturation", err)
	}
	if u.nombre() != 2 {
		t.Fatalf("%d processus alors que le maximum est 2", u.nombre())
	}
	p1.Arreter()
	r := <-c3
	if r.err != nil {
		t.Fatalf("troisieme : %v", r.err)
	}
	if u.nombre() != 3 || l.EnCours() != 2 {
		t.Errorf("processus lances %d, en cours %d", u.nombre(), l.EnCours())
	}
	p2.Arreter()
	r.p.Arreter()
	attendre(t, func() bool { return l.EnCours() == 0 }, "emplacements rendus")
}

func TestLanceurAttenteDepassee(t *testing.T) {
	l, _ := lanceurDe(t, 1, 2, 30*time.Millisecond)
	p, _ := l.Lancer(context.Background(), tache())
	defer p.Arreter()
	if _, err := l.Lancer(context.Background(), tache()); !errors.Is(err, ErrSaturation) {
		t.Errorf("erreur = %v", err)
	}
	if l.EnAttente() != 0 {
		t.Errorf("file non videe : %d", l.EnAttente())
	}
}

func TestLanceurSansFileRefuseTout(t *testing.T) {
	l, _ := lanceurDe(t, 1, 0, time.Second)
	p, _ := l.Lancer(context.Background(), tache())
	defer p.Arreter()
	if _, err := l.Lancer(context.Background(), tache()); !errors.Is(err, ErrSaturation) {
		t.Errorf("erreur = %v", err)
	}
}

func TestLanceurAnnulationPendantLAttente(t *testing.T) {
	l, _ := lanceurDe(t, 1, 2, time.Minute)
	p, _ := l.Lancer(context.Background(), tache())
	defer p.Arreter()
	ctx, annule := context.WithCancel(context.Background())
	c := make(chan error, 1)
	go func() { _, err := l.Lancer(ctx, tache()); c <- err }()
	attendre(t, func() bool { return l.EnAttente() == 1 }, "en file")
	annule()
	if err := <-c; !errors.Is(err, context.Canceled) {
		t.Errorf("erreur = %v", err)
	}
	if l.EnAttente() != 0 {
		t.Error("file non vidée")
	}
}

// CA3 : le client parti (contexte annule) tue le processus et rend l'emplacement.
func TestLanceurLeContexteAnnuleTueLeProcessus(t *testing.T) {
	l, u := lanceurDe(t, 1, 0, time.Second)
	ctx, annule := context.WithCancel(context.Background())
	p, err := l.Lancer(ctx, tache())
	if err != nil {
		t.Fatal(err)
	}
	annule()
	attendre(t, func() bool { return u.procs[0].nArret.Load() > 0 && l.EnCours() == 0 }, "processus arrete")
	_ = p.Attendre()
	// L'emplacement est reutilisable.
	p2, err := l.Lancer(context.Background(), tache())
	if err != nil {
		t.Fatal(err)
	}
	p2.Arreter()
	p2.Arreter() // idempotent
}

func TestLanceurRefuseUneTacheInvalideSansRienLancer(t *testing.T) {
	l, u := lanceurDe(t, 1, 0, time.Second)
	tc := tache()
	tc.Source = nil
	if _, err := l.Lancer(context.Background(), tc); !errors.Is(err, ErrArgumentRefuse) {
		t.Errorf("erreur = %v", err)
	}
	if u.nombre() != 0 || l.EnCours() != 0 {
		t.Error("un processus a ete lance")
	}
}

func TestLanceurEchecDeDemarrageRendLEmplacement(t *testing.T) {
	exe := &exeFaux{demarrer: func(context.Context, string, []string, io.ReadCloser) (domain.Processus, error) {
		return nil, errors.New("introuvable")
	}}
	l, _ := NouveauLanceur(Reglages{Ffmpeg: "ffmpeg", ProcessusMax: 1}, exe)
	if _, err := l.Lancer(context.Background(), tache()); err == nil {
		t.Fatal("pas d'erreur")
	}
	if l.EnCours() != 0 {
		t.Error("emplacement perdu")
	}
}

func TestNouveauLanceurValide(t *testing.T) {
	if _, err := NouveauLanceur(Reglages{Ffmpeg: "ffmpeg"}, nil); err == nil {
		t.Error("processus_max 0 accepte")
	}
	if _, err := NouveauLanceur(Reglages{ProcessusMax: 1}, nil); err == nil {
		t.Error("ffmpeg vide accepte")
	}
}

// US-24 CA4 : le refus d'un format porte un code et un message exploitables, vaut toujours
// domain.ErrNonLisible, et ne reprend du fichier que des noms de codec surs.
func TestCA4_RefusHEVCPorteUnCodeExploitable(t *testing.T) {
	_, err := Decider(&domain.Sonde{Conteneur: "matroska,webm", CodecVideo: "HEVC", CodecAudio: "aac"})
	var f *ErrFormat
	if !errors.Is(err, domain.ErrNonLisible) || !errors.As(err, &f) || !f.HEVC() {
		t.Fatalf("erreur = %v", err)
	}
	if f.CodeAPI() != "format_hevc_non_lisible" || !strings.Contains(f.MessageAPI(), "HEVC") {
		t.Errorf("%s / %s", f.CodeAPI(), f.MessageAPI())
	}
	_, err = Decider(&domain.Sonde{CodecVideo: "mpeg2video", CodecAudio: "aac"})
	if !errors.As(err, &f) || f.HEVC() || f.CodeAPI() != "format_non_lisible" || !strings.Contains(f.MessageAPI(), "mpeg2video") {
		t.Errorf("autre codec : %v %s", err, f.MessageAPI())
	}
	// Un « codec » hostile (vient d'un fichier du fournisseur) n'entre pas dans le message.
	_, err = Decider(&domain.Sonde{CodecVideo: "<script>alert(1)</script>", CodecAudio: "aac"})
	if !errors.As(err, &f) || strings.Contains(f.MessageAPI(), "<") {
		t.Errorf("codec non sur dans le message : %q", f.MessageAPI())
	}
}

// Un HEVC recopie en mp4 doit etre etiquete hvc1 (ffmpeg ecrit hev1, que plusieurs navigateurs
// refusent) ; un autre codec ne recoit aucune etiquette (ffmpeg refuserait hvc1 sur du H.264).
func TestArgumentsEtiquetteHvc1SeulementPourLHEVC(t *testing.T) {
	tc := tache()
	a, err := Arguments(tc, urlLocaleTest)
	if err != nil || contient(a, "-tag:v", "hvc1") {
		t.Fatalf("sans HEVC : pas d'etiquette attendue (%v, %v)", a, err)
	}
	tc.HEVC = true
	a, err = Arguments(tc, urlLocaleTest)
	if err != nil || !contient(a, "-c:v", "copy", "-tag:v", "hvc1") {
		t.Fatalf("avec HEVC : -c:v copy -tag:v hvc1 attendu (%v, %v)", a, err)
	}
}

// aac_adtstoasc seulement pour un audio AAC recopie : jamais pour un autre codec (le filtre
// le rejette : « Invalid argument »), ni quand l'audio est reencode.
func TestArgumentsFiltreAAC(t *testing.T) {
	cas := []struct {
		mode    domain.Mode
		aac     bool
		attendu bool
	}{
		{domain.ModeRemux, true, true},
		{domain.ModeRemux, false, false},
		{domain.ModeAudioConverti, true, false},
	}
	for _, c := range cas {
		a, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: c.mode, AudioAAC: c.aac}, urlLocaleTest)
		if err != nil {
			t.Fatal(err)
		}
		if got := contient(a, "-bsf:a", "aac_adtstoasc"); got != c.attendu {
			t.Errorf("mode %s, aac %v : filtre %v, attendu %v (%v)", c.mode, c.aac, got, c.attendu, a)
		}
	}
}

// Replay : -ss APRES l'entree (la source ne saute pas) ; film ordinaire : AVANT. Idem en eco.
func TestArgumentsSautEnLecture(t *testing.T) {
	position := func(a []string, v string) int {
		for i, x := range a {
			if x == v {
				return i
			}
		}
		return -1
	}
	for _, replay := range []bool{false, true} {
		tache := domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeAudioConverti, Debut: 5 * time.Second, SautEnLecture: replay}
		a, err := Arguments(tache, urlLocaleTest)
		if err != nil {
			t.Fatal(err)
		}
		e, err := ArgumentsEco(tache, urlLocaleTest, CibleEco{Hauteur: 480, DebitKbps: 1200})
		if err != nil {
			t.Fatal(err)
		}
		for nom, args := range map[string][]string{"remux": a, "eco": e} {
			ss, i := position(args, "-ss"), position(args, "-i")
			if ss < 0 || i < 0 || (ss > i) != replay {
				t.Errorf("%s, replay %v : -ss en %d, -i en %d (%v)", nom, replay, ss, i, args)
			}
		}
	}
}

// Sortie MKV (box IPTV, reprise a la position) : tout recopie, toutes les pistes audio, aucun
// reglage propre au mp4 ; refusee hors du remux.
func TestArgumentsMatroska(t *testing.T) {
	a, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, Debut: time.Minute, Matroska: true, HEVC: true, AudioAAC: true}, urlLocaleTest)
	if err != nil {
		t.Fatal(err)
	}
	l := strings.Join(a, " ")
	if !strings.HasSuffix(l, "-map 0:v:0? -map 0:a? -sn -dn -c copy -f matroska pipe:1") || strings.Contains(l, "hvc1") || strings.Contains(l, "movflags") || strings.Contains(l, "adtstoasc") {
		t.Errorf("arguments : %s", l)
	}
	if _, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeAudioConverti, Matroska: true}, urlLocaleTest); err == nil {
		t.Error("MKV en audio converti accepte")
	}
}

func TestArgumentsHLS(t *testing.T) {
	a, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, HEVC: true, HLS: "/var/lib/mytv/hls/vod/vod-1"}, urlLocaleTest)
	if err != nil {
		t.Fatal(err)
	}
	l := strings.Join(a, " ")
	if !strings.Contains(l, "-tag:v hvc1") || strings.Contains(l, "pipe:1") || strings.Contains(l, "movflags") ||
		!strings.HasSuffix(l, "-f hls -hls_time 6 -hls_list_size 0 -hls_playlist_type event -hls_segment_type fmp4 -hls_fmp4_init_filename init.mp4 "+
			"-hls_flags independent_segments+temp_file -hls_segment_filename /var/lib/mytv/hls/vod/vod-1/seg%05d.m4s /var/lib/mytv/hls/vod/vod-1/index.m3u8") {
		t.Errorf("arguments : %s", l)
	}
	for _, d := range []string{"relatif/x", "/a%d", "-x", "/a\nb"} {
		if _, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, HLS: d}, urlLocaleTest); err == nil {
			t.Errorf("dossier %q accepte", d)
		}
	}
	h, _ := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, AudioAAC: true, HLS: "/x"}, urlLocaleTest)
	if l := strings.Join(h, " "); strings.Contains(l, "aac_adtstoasc") || strings.Contains(l, "fmp4") ||
		!strings.HasSuffix(l, "-hls_segment_type mpegts -hls_flags independent_segments+temp_file -hls_segment_filename /x/seg%05d.ts /x/index.m3u8") {
		t.Errorf("h264 en MPEG-TS : %s", l)
	}
	if _, err := Arguments(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, HLS: "/x", Matroska: true}, urlLocaleTest); err == nil {
		t.Error("HLS et MKV acceptes ensemble")
	}
	e, err := ArgumentsEco(domain.TacheRemux{Source: sourceOctets("x"), Mode: domain.ModeRemux, HLS: "/x"}, urlLocaleTest, CibleEco{Hauteur: 480, DebitKbps: 1200})
	if err != nil || !strings.HasSuffix(strings.Join(e, " "), "/x/seg%05d.ts /x/index.m3u8") || !strings.Contains(strings.Join(e, " "), "libx264") {
		t.Errorf("eco HLS : %v %v", e, err)
	}
}

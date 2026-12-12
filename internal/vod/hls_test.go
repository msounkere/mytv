package vod

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mytv/internal/domain"
	"mytv/internal/remux"
	"mytv/internal/testutil/fauxiptv"
)

func TestDeciderHLS(t *testing.T) {
	cas := []struct {
		nom          string
		video, audio string
		c            capacitesHLS
		mode         domain.Mode
		refus        bool
	}{
		{"h264 aac", "h264", "aac", capacitesHLS{}, domain.ModeRemux, false},
		{"eac3 sans capacite", "h264", "eac3", capacitesHLS{}, domain.ModeAudioConverti, false},
		{"eac3 annonce mais converti", "h264", "eac3", capacitesHLS{eac3: true}, domain.ModeAudioConverti, false},
		{"ac3 annonce mais converti", "h264", "ac3", capacitesHLS{ac3: true}, domain.ModeAudioConverti, false},
		{"ac3 avec eac3 seul", "h264", "ac3", capacitesHLS{eac3: true}, domain.ModeAudioConverti, false},
		{"mp3 converti", "h264", "mp3", capacitesHLS{}, domain.ModeAudioConverti, false},
		{"dts converti", "h264", "dts", capacitesHLS{eac3: true, ac3: true}, domain.ModeAudioConverti, false},
		{"hevc refuse", "hevc", "aac", capacitesHLS{}, "", true},
		{"hevc annonce", "hevc", "eac3", capacitesHLS{hevc: true, eac3: true}, domain.ModeAudioConverti, false},
		{"hevc aac recopie", "hevc", "aac", capacitesHLS{hevc: true}, domain.ModeRemux, false},
		{"vp9 refuse", "vp9", "aac", capacitesHLS{hevc: true}, "", true},
		{"audio seul", "", "aac", capacitesHLS{}, domain.ModeRemux, false},
	}
	for _, c := range cas {
		d, err := deciderHLS(c.c)(&domain.Sonde{Conteneur: "matroska,webm", CodecVideo: c.video, CodecAudio: c.audio})
		if c.refus {
			if !errors.Is(err, domain.ErrNonLisible) {
				t.Errorf("%s : attendu un refus, obtenu %v %v", c.nom, d, err)
			}
			continue
		}
		if err != nil || d.Mode != c.mode {
			t.Errorf("%s : %v %v, attendu %s", c.nom, d.Mode, err, c.mode)
		}
	}
	if _, err := deciderHLS(capacitesHLS{})(nil); err == nil {
		t.Error("sonde absente acceptee")
	}
}

func TestLireCapacitesHLS(t *testing.T) {
	req := httptest.NewRequest("GET", "/x?cap=hevc,EAC3,inconnu", nil)
	req.Header.Set("X-Mytv-Capacites", "ac3")
	if c := lireCapacitesHLS(req); c != (capacitesHLS{hevc: true, eac3: true, ac3: true}) || c.String() != "hevc,eac3,ac3" {
		t.Errorf("capacites = %+v", c)
	}
}

// bancHLS : le banc habituel, un VRAI ffmpeg, et un serveur qui route /hls/<fichier>?id=...
// vers ServirHLS et le reste vers Servir.
func bancHLS(t *testing.T, contenu []byte) (*banc, *remux.Lanceur, *httptest.Server) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg absent")
	}
	dossier := t.TempDir()
	b := nouveauBanc(t, fauxiptv.Options{ContenuFilm: func(nom string) ([]byte, bool) { return contenu, nom == "2002.mkv" }},
		func(r *Reglages) { r.DossierHLS = dossier; r.PremierOctet = 20 * time.Second })
	b.sondeur.sonde = domain.Sonde{Conteneur: "matroska,webm", CodecVideo: "h264", CodecAudio: "ac3", Duree: 12 * time.Second}
	lanceur, err := remux.NouveauLanceur(remux.Reglages{Ffmpeg: ffmpeg, ProcessusMax: 2, Reprises: 2}, remux.ExecOS{})
	if err != nil {
		t.Fatal(err)
	}
	b.svc.dep.Lanceur = lanceur
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := domain.ContenuID(req.URL.Query().Get("id"))
		var err error
		if f, ok := strings.CutPrefix(req.URL.Path, "/hls/"); ok {
			err = b.svc.ServirHLS(w, req, req.Header.Get("X-Session"), id, f)
		} else {
			err = b.svc.Servir(w, req, req.Header.Get("X-Session"), id)
		}
		if err != nil && w.Header().Get("Content-Type") == "" {
			http.Error(w, err.Error(), StatutHTTP(err))
		}
	}))
	t.Cleanup(func() {
		b.svc.ArreterHLS()
		srv.Close()
	})
	return b, lanceur, srv
}

func requeteHLS(t *testing.T, srv *httptest.Server, chemin string, entetes ...string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+chemin, nil)
	req.Header.Set("X-Session", "s1")
	for i := 0; i+1 < len(entetes); i += 2 {
		req.Header.Set(entetes[i], entetes[i+1])
	}
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Body.Close()
	corps, err := io.ReadAll(rep.Body)
	if err != nil {
		t.Fatal(err)
	}
	return rep, corps
}

func filmMKVAC3(t *testing.T) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg absent")
	}
	f := filepath.Join(t.TempDir(), "film.mkv")
	gen := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=12",
		"-f", "lavfi", "-i", "sine=duration=12", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-y", f)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("generation impossible : %v %s", err, out)
	}
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Le cas de l'iPhone : un MKV h264 + AC3, illisible tel quel, est servi en HLS conforme a ce
// qu'exige Safari. Playlist EVENT avec segment d'initialisation ; segments servis comme de vrais
// fichiers : la sonde « Range: bytes=0-1 » de Safari recoit 206 et Content-Range. La playlist
// relue reutilise la meme conversion ; le bail est rendu des que tout est converti.
func TestHLSFilmConvertiPourSafari(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	b, lanceur, srv := bancHLS(t, filmMKVAC3(t))

	rep, pl := requeteHLS(t, srv, "/hls/index.m3u8?id=iptva:2002&cap=")
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("playlist : %d %v %s", rep.StatusCode, rep.Header, pl)
	}
	texte := string(pl)
	if !strings.HasPrefix(texte, "#EXTM3U\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n") {
		t.Errorf("EXT-X-START absent : un lecteur commencerait a la fin de ce qui est converti\n%s", texte)
	}
	if !strings.Contains(texte, "#EXT-X-PLAYLIST-TYPE:EVENT") || !strings.Contains(texte, `#EXT-X-MAP:URI="init.mp4"`) ||
		!strings.Contains(texte, "seg00000.m4s") {
		t.Fatalf("playlist inattendue :\n%s", texte)
	}
	if rep.Header.Get("X-Mytv-Mode") != "audio" || rep.Header.Get("X-Mytv-Duree") != "12" {
		t.Errorf("en-tetes : mode %q duree %q", rep.Header.Get("X-Mytv-Mode"), rep.Header.Get("X-Mytv-Duree"))
	}

	// La sonde de Safari sur le segment d'initialisation.
	rep, deux := requeteHLS(t, srv, "/hls/init.mp4?id=iptva:2002", "Range", "bytes=0-1")
	if rep.StatusCode != http.StatusPartialContent || len(deux) != 2 || !strings.HasPrefix(rep.Header.Get("Content-Range"), "bytes 0-1/") {
		t.Fatalf("init.mp4 avec Range : %d %v (%d octets)", rep.StatusCode, rep.Header, len(deux))
	}
	rep, init := requeteHLS(t, srv, "/hls/init.mp4?id=iptva:2002")
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "video/mp4" || string(init[4:8]) != "ftyp" || rep.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("init.mp4 : %d %v", rep.StatusCode, rep.Header)
	}
	rep, seg := requeteHLS(t, srv, "/hls/seg00000.m4s?id=iptva:2002")
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "video/iso.segment" || len(seg) < 1000 {
		t.Fatalf("segment : %d %v (%d octets)", rep.StatusCode, rep.Header, len(seg))
	}
	if !bytes.Contains(seg, []byte("moof")) {
		t.Error("le segment n'est pas du mp4 fragmente")
	}

	// La playlist relue (un lecteur la relit toutes les quelques secondes) : meme conversion.
	attendre(t, func() bool {
		_, pl := requeteHLS(t, srv, "/hls/index.m3u8?id=iptva:2002&cap=")
		return strings.Contains(string(pl), "#EXT-X-ENDLIST")
	}, "film entierement converti")
	if n := b.instr.valeur("vod_hls_sessions_total"); n != 1 {
		t.Errorf("sessions HLS = %v (la playlist relue doit reutiliser la conversion)", n)
	}
	attendre(t, func() bool { return b.baux.bail("s1").libere.Load() >= 1 }, "bail rendu apres la conversion")
	attendre(t, func() bool { return lanceur.EnCours() == 0 }, "ffmpeg termine")

	// Segment inconnu : 404 ; nom hors liste : 404 sans toucher au disque.
	if rep, _ := requeteHLS(t, srv, "/hls/seg09999.m4s?id=iptva:2002"); rep.StatusCode != 404 {
		t.Errorf("segment absent : %d", rep.StatusCode)
	}
	if rep, _ := requeteHLS(t, srv, "/hls/..%2Fsecret?id=iptva:2002"); rep.StatusCode != 404 {
		t.Errorf("nom hors liste : %d", rep.StatusCode)
	}
}

// D'autres capacites annoncees font une autre lecture (l'AC3 reste converti en AAC) ;
// une autre lecture de la session (ici un film en progressif) arrete la lecture HLS : dossier
// efface, segments refuses.
func TestHLSRemplaceeParUneAutreLecture(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	b, _, srv := bancHLS(t, filmMKVAC3(t))
	rep, _ := requeteHLS(t, srv, "/hls/index.m3u8?id=iptva:2002&cap=")
	if rep.StatusCode != 200 || rep.Header.Get("X-Mytv-Mode") != "audio" {
		t.Fatalf("premiere playlist : %d %s", rep.StatusCode, rep.Header.Get("X-Mytv-Mode"))
	}
	premier := b.svc.sessionHLSDe(cleSession("iptva", "s1")).dossier

	rep, _ = requeteHLS(t, srv, "/hls/index.m3u8?id=iptva:2002&cap=ac3")
	if rep.StatusCode != 200 || rep.Header.Get("X-Mytv-Mode") != "audio" {
		t.Fatalf("AC3 annonce : %d %s", rep.StatusCode, rep.Header.Get("X-Mytv-Mode"))
	}
	attendre(t, func() bool { _, err := os.Stat(premier); return os.IsNotExist(err) }, "dossier de la premiere lecture efface")
	second := b.svc.sessionHLSDe(cleSession("iptva", "s1")).dossier

	b.sondeur.sonde = sondeMP4
	rep, _ = requeteHLS(t, srv, "/film?id=iptva:2001", "Range", "bytes=0-9")
	if rep.StatusCode != http.StatusPartialContent {
		t.Fatalf("film progressif : %d", rep.StatusCode)
	}
	attendre(t, func() bool { _, err := os.Stat(second); return os.IsNotExist(err) }, "lecture HLS arretee par l'autre film")
	if rep, _ := requeteHLS(t, srv, "/hls/seg00000.m4s?id=iptva:2002"); rep.StatusCode != 404 {
		t.Errorf("segment d'une lecture arretee : %d", rep.StatusCode)
	}
}

func TestHLSInactifSansDossier(t *testing.T) {
	b := nouveauBanc(t, fauxiptv.Options{}, nil)
	req := httptest.NewRequest("GET", "/x", nil)
	err := b.svc.ServirHLS(httptest.NewRecorder(), req, "s1", "iptva:2002", "index.m3u8")
	if !errors.Is(err, ErrHLSInactif) || StatutHTTP(err) != 501 {
		t.Errorf("sans dossier : %v (%d)", err, StatutHTTP(err))
	}
	if err := b.svc.ServirHLS(httptest.NewRecorder(), req, "s1", "iptva:2002", "seg00000.m4s"); !errors.Is(err, ErrSessionHLS) || StatutHTTP(err) != 404 {
		t.Errorf("segment sans lecture : %v", err)
	}
	if err := b.svc.ServirHLS(httptest.NewRecorder(), req, "s1", "iptva:2002", "../x"); !errors.Is(err, domain.ErrNonTrouve) {
		t.Errorf("nom refuse : %v", err)
	}
}

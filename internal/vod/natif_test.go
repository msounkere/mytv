package vod

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"mytv/internal/domain"
	"mytv/internal/testutil/fauxiptv"
)

// Lot 11 : une box IPTV (client « natif ») recoit le fichier TEL QUEL, quel que soit son format :
// ni sonde ni ffmpeg, octets exacts, type d'apres l'extension, Range relaye.
func TestClientNatifRecoitLeFichierTelQuel(t *testing.T) {
	b := nouveauBanc(t, fauxiptv.Options{}, nil)
	b.sondeur.sonde = domain.Sonde{Conteneur: "avi", CodecVideo: "mpeg2video", CodecAudio: "dts"} // illisible pour un navigateur
	rep, corps := b.getCast("iptva:2002", "s1", ClientNatif)
	if rep.StatusCode != 200 {
		t.Fatalf("statut %d", rep.StatusCode)
	}
	attendu, err := http.Get(b.faux.URL() + "/movie/" + b.faux.Utilisateur() + "/" + b.faux.MotDePasse() + "/2002.mkv")
	if err != nil {
		t.Fatal(err)
	}
	defer attendu.Body.Close()
	tout, _ := io.ReadAll(attendu.Body)
	if !bytes.Equal(corps, tout) {
		t.Error("octets differents du fichier du fournisseur")
	}
	if ct := rep.Header.Get("Content-Type"); ct != "video/x-matroska" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rep.Header.Get("X-Mytv-Mode") != "direct" || len(b.lanceur.liste()) != 0 {
		t.Errorf("mode %q, %d ffmpeg", rep.Header.Get("X-Mytv-Mode"), len(b.lanceur.liste()))
	}
	if b.instr.valeur("vod_relais_natif_total") != 1 {
		t.Error("relais natif non compte")
	}
	if len(b.sondeur.appels) != 0 {
		t.Errorf("sonde appelee pour un client natif : %v", b.sondeur.appels)
	}
	// Deplacement de la box : Range relaye, octets exacts.
	req, _ := http.NewRequest("GET", b.http.URL+"/?id=iptva:2002", nil)
	req.Header.Set("X-Session", "s1")
	req.Header.Set("X-Mytv-Client", ClientNatif)
	req.Header.Set("Range", "bytes=1000-1999")
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	m, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 206 || !bytes.Equal(m, tout[1000:2000]) {
		t.Errorf("Range : statut %d, %d octets", r2.StatusCode, len(m))
	}
}

// Reprise a une position par une box (« En cours ») : un fichier relaye ne peut pas commencer
// au milieu ; ffmpeg saute a la position et recopie tout en MKV, sans sonde.
func TestClientNatifRepriseEnMKV(t *testing.T) {
	b := nouveauBanc(t, fauxiptv.Options{}, nil)
	b.lanceur.surLancer = func(p *procTest) {
		_, _ = p.pw.Write([]byte("mkv"))
		p.mourir(nil)
	}
	req, _ := http.NewRequest("GET", b.http.URL+"/?id=iptva:2002&t=1790", nil)
	req.Header.Set("X-Session", "s1")
	req.Header.Set("X-Mytv-Client", ClientNatif)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Body.Close()
	_, _ = io.ReadAll(rep.Body)
	if ct := rep.Header.Get("Content-Type"); ct != "video/x-matroska" {
		t.Errorf("Content-Type = %q", ct)
	}
	ps := b.lanceur.liste()
	if len(ps) != 1 {
		t.Fatalf("%d ffmpeg", len(ps))
	}
	if tc := ps[0].tache; !tc.Matroska || tc.Mode != domain.ModeRemux || tc.Debut != 1790*time.Second {
		t.Errorf("tache %+v", tc)
	}
	if len(b.sondeur.appels) != 0 {
		t.Errorf("sonde appelee : %v", b.sondeur.appels)
	}
}

// Le fournisseur repond une page d'erreur (200, text/html, sans longueur) au lieu du fichier :
// ErrContenuIndisponible (502), ni « format non lisible » ni erreur interne ; aucun ffmpeg.
func TestPageDErreurDuFournisseur(t *testing.T) {
	for _, client := range []string{"", ClientNatif} {
		b := nouveauBanc(t, fauxiptv.Options{}, nil)
		b.faux.Programmer(fauxiptv.Panne{Cible: fauxiptv.CibleFilm, PageErreur: true, Fois: 10})
		rep, _ := b.getCast("iptva:2002", "s1", client)
		err := b.derniereErreur()
		if rep.StatusCode != 502 || !errors.Is(err, domain.ErrContenuIndisponible) {
			t.Errorf("client %q : statut %d, erreur %v", client, rep.StatusCode, err)
		}
	}
}

// Le HEAD (ce que lit l'interface) dit la meme chose que le GET quand le fournisseur sert une
// page d'erreur, meme si la sonde du film est deja en memoire.
func TestHEADVoitLaPageDErreurDuFournisseur(t *testing.T) {
	b := nouveauBanc(t, fauxiptv.Options{}, nil)
	if rep, _ := b.getCast("iptva:2002", "s1", ""); rep.StatusCode != 200 {
		t.Fatalf("premiere lecture : %d", rep.StatusCode)
	}
	b.faux.Programmer(fauxiptv.Panne{Cible: fauxiptv.CibleFilm, PageErreur: true, Fois: 10})
	req, _ := http.NewRequest("HEAD", b.http.URL+"/?id=iptva:2002", nil)
	req.Header.Set("X-Session", "s1")
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rep.Body.Close()
	if rep.StatusCode != 502 || !errors.Is(b.derniereErreur(), domain.ErrContenuIndisponible) {
		t.Errorf("HEAD : %d", rep.StatusCode)
	}
}

// US-48 CA3 : le type annonce d'avance au televiseur (TypeNatif, d'apres l'extension du catalogue)
// est exactement celui que sert le relais natif, en GET comme en HEAD (un televiseur DLNA sonde
// souvent par HEAD) ; une reprise a une position est servie en MKV (TypeNatifDecale).
func TestCA3_US48_TypeNatifEgalAuTypeServi(t *testing.T) {
	attendus := map[string]string{"mkv": "video/x-matroska", "mp4": "video/mp4", "m4v": "video/mp4",
		"avi": "video/x-msvideo", "ts": "video/mp2t"}
	b := nouveauBanc(t, fauxiptv.Options{}, nil)
	for ext, attendu := range attendus {
		if got := TypeNatif(ext); got != attendu {
			t.Errorf("TypeNatif(%q) = %q, %q attendu", ext, got, attendu)
		}
		if got := TypeNatif(strings.ToUpper(ext)); got != attendu {
			t.Errorf("TypeNatif(%q) = %q (casse ignoree attendue)", strings.ToUpper(ext), got)
		}
		id := "iptva:77123." + ext
		rep, _ := b.getCast(id, "s1", ClientNatif)
		if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != attendu {
			t.Errorf("GET %s : %d %q, %q attendu", id, rep.StatusCode, rep.Header.Get("Content-Type"), attendu)
		}
		req, _ := http.NewRequest("HEAD", b.http.URL+"/?id="+id, nil)
		req.Header.Set("X-Session", "s1")
		req.Header.Set("X-Mytv-Client", ClientNatif)
		h, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		h.Body.Close()
		if h.StatusCode != 200 || h.Header.Get("Content-Type") != attendu {
			t.Errorf("HEAD %s : %d %q, %q attendu", id, h.StatusCode, h.Header.Get("Content-Type"), attendu)
		}
	}
	for _, ext := range []string{"", "flv", "exe"} {
		if got := TypeNatif(ext); got != "" {
			t.Errorf("TypeNatif(%q) = %q : vide attendu (type inconnu, absent du lien)", ext, got)
		}
	}
	// Un episode avi repris a une position : MKV, quel que soit le conteneur d'origine.
	b.lanceur.surLancer = func(p *procTest) {
		_, _ = p.pw.Write([]byte("mkv"))
		p.mourir(nil)
	}
	req, _ := http.NewRequest("GET", b.http.URL+"/?id=iptva:77123.avi&t=60", nil)
	req.Header.Set("X-Session", "s1")
	req.Header.Set("X-Mytv-Client", ClientNatif)
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(rep.Body)
	rep.Body.Close()
	if ct := rep.Header.Get("Content-Type"); ct != TypeNatifDecale {
		t.Errorf("reprise a une position : %q, %q attendu", ct, TypeNatifDecale)
	}
}

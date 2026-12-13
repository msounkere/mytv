package api

// US-48 : liens signes « natifs » pour les televiseurs DLNA (direct en MPEG-TS continu, contenu
// relaye tel quel, type MIME annonce, en-tetes DLNA, HEAD sans fournisseur).

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mytv/internal/domain"
)

// nouveauBancDLNA : le banc cast, avec le faux relais du direct (fenetre qui avance, sessions et
// fins de lecture notees) et la fausse lecture qui note le client, la position et la plage.
func nouveauBancDLNA(t *testing.T) (*bancCast, *relaisDirectFaux, *lectureNative) {
	t.Helper()
	rel := &relaisDirectFaux{sessions: map[string]bool{}}
	l := &lectureNative{}
	b := nouveauBancCast(t, func(o *Options) {
		o.Live = rel
		o.FinLive = rel
		o.Lecture = l
	})
	rel.auth = b.svc.AuthentifierLecture
	b.st.films = []domain.Film{
		{ID: "a:1", FournisseurID: "a", Numero: "1", Extension: "mkv"},
		{ID: "a:2", FournisseurID: "a", Numero: "2", Extension: "AVI"},
		{ID: "a:3", FournisseurID: "a", Numero: "3"},
	}
	return b, rel, l
}

// lienBrut : la reponse JSON de /cast/lien telle quelle (pour voir les champs absents).
func (b *bancCast) lienBrut(c *http.Cookie, lecture, parametres string) map[string]any {
	b.t.Helper()
	corps, _ := json.Marshal(map[string]string{"lecture": lecture, "parametres": parametres})
	rec := b.requete("POST", "/api/v1/cast/lien", string(corps), avec(c))
	if rec.Code != 200 {
		b.t.Fatalf("lien %s %s : %d %s", lecture, parametres, rec.Code, rec.Body)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		b.t.Fatal(err)
	}
	return m
}

// enTeteBrut lit un en-tete sous son nom EXACT (sans canonisation) : les en-tetes DLNA sont
// poses dans leur casse d'usage, et c'est elle qu'on verifie.
func enTeteBrut(h http.Header, nom string) []string { return h[nom] }

func dlna(r *http.Request) { r.Header.Set("getcontentFeatures.dlna.org", "1") }

// borne limite une requete a deux secondes : un flux continu servi a tort ne bloque pas le test,
// il echoue (200 au lieu du refus).
func borne(t *testing.T) func(*http.Request) {
	return func(r *http.Request) {
		ctx, annuler := context.WithTimeout(r.Context(), 2*time.Second)
		t.Cleanup(annuler)
		*r = *r.WithContext(ctx)
	}
}

// ouvrirTS lance un GET sur le flux continu par un vrai serveur ; couper() arrete le televiseur.
func ouvrirTS(t *testing.T, h http.Handler, chemin string, mod ...func(*http.Request)) (rep *http.Response, couper func()) {
	t.Helper()
	srv := httptest.NewServer(h)
	ctx, annuler := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+chemin, nil)
	for _, m := range mod {
		m(req)
	}
	rep, err := http.DefaultClient.Do(req)
	if err != nil {
		annuler()
		srv.Close()
		t.Fatal(err)
	}
	return rep, func() {
		annuler()
		rep.Body.Close()
		srv.Close()
	}
}

// lireSegments lit n segments « SEGn; » du faux relais (le bourrage eventuel est ignore).
func lireSegments(t *testing.T, rep *http.Response, n int) []string {
	t.Helper()
	lu := bufio.NewReader(rep.Body)
	var segs []string
	for limite := time.Now().Add(10 * time.Second); len(segs) < n && time.Now().Before(limite); {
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

// ---------------------------------------------------------------- CA1 : le direct en .ts

// CA1 : `lecture = /api/v1/live/<chaine>.ts` donne un lien /cast/<jeton>/live/<chaine>.ts, de
// meme ressource (donc de meme jeton) que la playlist ; le GET sert un MPEG-TS CONTINU (moteur de
// la box), au nom de la session d'alice, et la place est rendue quand le televiseur coupe.
func TestCA1_US48_LienTSDuDirectContinu(t *testing.T) {
	b, rel, _ := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	sess := b.sessionDe(c)
	l := b.lien(c, "/api/v1/live/100.ts", "")
	if !strings.HasSuffix(l.URL, "/live/100.ts") || strings.Contains(l.URL, "?") {
		t.Fatalf("lien : %s", l.URL)
	}
	if p := prefixeDe(t, b.lien(c, "/api/v1/live/100.m3u8", "").URL); p != prefixeDe(t, l.URL) {
		t.Errorf("le .ts et le .m3u8 d'une chaine portent le meme jeton : %s / %s", p, l.URL)
	}
	rep, couper := ouvrirTS(t, b.h, l.URL)
	if rep.StatusCode != 200 || rep.Header.Get("Content-Type") != "video/mp2t" {
		couper()
		t.Fatalf("%d %q", rep.StatusCode, rep.Header.Get("Content-Type"))
	}
	segs := lireSegments(t, rep, 6)
	couper()
	if len(segs) < 6 || segs[0] != "SEG103" {
		t.Fatalf("segments : %v (depart a trois segments du bord, SEG103, attendu)", segs)
	}
	for i := 1; i < len(segs); i++ {
		var a, z int
		fmt.Sscanf(segs[i-1], "SEG%d", &a)
		fmt.Sscanf(segs[i], "SEG%d", &z)
		if z != a+1 {
			t.Fatalf("ordre rompu (trou ou doublon) : %v", segs)
		}
	}
	attendreQue(t, func() bool { rel.mu.Lock(); defer rel.mu.Unlock(); return len(rel.fins) == 1 }, "place rendue au depart du televiseur")
	rel.mu.Lock()
	defer rel.mu.Unlock()
	if len(rel.sessions) != 1 || !rel.sessions[sess] {
		t.Errorf("le relais doit etre lu au nom de la session d'alice %q : %v", sess, rel.sessions)
	}
}

// CA1 : memes controles que le .m3u8 : un jeton n'ouvre que SA chaine (ni une autre chaine, ni
// depuis un lien de contenu), un jeton expire ou d'une session revoquee est refuse ; aucun refus
// ne touche au relais. Les chemins hors schema repondent 404.
func TestCA1_US48_TSRessourceEtrangereRefusee(t *testing.T) {
	b, rel, _ := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	p := prefixeDe(t, b.lien(c, "/api/v1/live/100.ts", "").URL)
	pv := prefixeDe(t, b.lien(c, "/api/v1/vod/a:1", "client=natif").URL)
	for _, chemin := range []string{p + "/live/200.ts", pv + "/live/100.ts", p + "x/live/100.ts"} {
		for _, m := range []string{"GET", "HEAD"} {
			rec := b.requete(m, chemin, "", borne(t))
			if rec.Code != 401 || rec.Header().Get("X-Mytv-Erreur") != "jeton_invalide" {
				t.Errorf("%s %s : %d (401 jeton_invalide attendu)", m, chemin, rec.Code)
			}
		}
	}
	for _, chemin := range []string{p + "/live/100.ts/x", p + "/live/100.tsx", p + "/live/.ts"} {
		if rec := b.requete("GET", chemin, "", borne(t)); rec.Code != 404 && rec.Code != 401 {
			t.Errorf("%s : %d (refus attendu)", chemin, rec.Code)
		}
	}
	rel.mu.Lock()
	vu := rel.appels + len(rel.sessions)
	rel.mu.Unlock()
	if vu != 0 {
		t.Errorf("un refus ne doit jamais lire le relais : %d", vu)
	}
	// La bonne chaine, elle, passe (HEAD : sans flux).
	if rec := b.requete("HEAD", p+"/live/100.ts", ""); rec.Code != 200 {
		t.Errorf("ressource du jeton : %d", rec.Code)
	}
	// Expiration, puis revocation.
	b.decalage.Store(int64(12*time.Hour + time.Second))
	if rec := b.requete("HEAD", p+"/live/100.ts", ""); rec.Code != 401 {
		t.Errorf("expire : %d", rec.Code)
	}
	b.decalage.Store(0)
	if rec := b.requete("POST", "/api/v1/deconnexion", "", avec(c)); rec.Code != 204 {
		t.Fatalf("deconnexion : %d", rec.Code)
	}
	if rec := b.requete("GET", p+"/live/100.ts", "", borne(t)); rec.Code != 401 {
		t.Errorf("session revoquee : %d", rec.Code)
	}
}

// CA1 : la traduction des chemins (lien et requete signee).
func TestCA1_US48_CheminsTS(t *testing.T) {
	c, ok := ressourceCast(Prefixe + "/live/100.ts")
	if !ok || c.ressource != "live:100" || c.chemin != "live/100.ts" || c.genre != genreLiveTS || c.hls {
		t.Errorf("lien .ts : %+v %v", c, ok)
	}
	for _, l := range []string{Prefixe + "/live/1/2.ts", Prefixe + "/live/.ts", Prefixe + "/live/100.ts?x", Prefixe + "/live/100.mp4"} {
		if _, ok := ressourceCast(l); ok {
			t.Errorf("%s accepte", l)
		}
	}
	if r, ok := ressourceDuChemin("live/100.ts"); !ok || r != "live:100" {
		t.Errorf("live/100.ts : %q %v", r, ok)
	}
	// Un segment du relais (qui finit aussi en .ts) reste un segment de SA chaine.
	if r, ok := ressourceDuChemin("live/100/seg/abc.ts"); !ok || r != "live:100" {
		t.Errorf("segment : %q %v", r, ok)
	}
	for _, ch := range []string{"live/1/2.ts", "live/.ts", "live/a b.ts"} {
		if _, ok := ressourceDuChemin(ch); ok {
			t.Errorf("%s accepte", ch)
		}
	}
}

// ---------------------------------------------------------------- CA2 : client=natif

// CA2 : `client=natif` pour un contenu : la requete signee est servie avec X-Mytv-Client: natif,
// Range relaye ; avec `t=`, la position passe et la plage est retiree (flux decale fabrique).
// Sans le parametre, rien ne change. Pour le direct et le HLS il est ignore (retire du lien).
func TestCA2_US48_ClientNatifPourUnContenu(t *testing.T) {
	b, _, l := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	v := b.lien(c, "/api/v1/vod/a:1", "client=natif")
	if !strings.HasSuffix(v.URL, "/vod/a:1?client=natif") {
		t.Fatalf("lien : %s", v.URL)
	}
	rec := b.requete("GET", v.URL, "", func(r *http.Request) { r.Header.Set("Range", "bytes=100-199") })
	if rec.Code != 200 || rec.Body.String() != "octets:a:1" {
		t.Fatalf("GET natif : %d %s", rec.Code, rec.Body)
	}
	vd := b.lien(c, "/api/v1/vod/a:1", "client=natif&t=120")
	b.requete("GET", vd.URL, "", func(r *http.Request) { r.Header.Set("Range", "bytes=100-199") })
	sans := b.lien(c, "/api/v1/vod/a:1", "qualite=auto")
	b.requete("GET", sans.URL, "", func(r *http.Request) { r.Header.Set("Range", "bytes=0-") })
	l.mu.Lock()
	clients, plages, debuts := append([]string(nil), l.clients...), append([]string(nil), l.plages...), append([]string(nil), l.debuts...)
	l.mu.Unlock()
	if len(clients) != 3 {
		t.Fatalf("lectures : %v", clients)
	}
	if clients[0] != "natif" || plages[0] != "bytes=100-199" || debuts[0] != "" {
		t.Errorf("natif : client %q plage %q t %q", clients[0], plages[0], debuts[0])
	}
	if clients[1] != "natif" || plages[1] != "" || debuts[1] != "120" {
		t.Errorf("natif decale : client %q plage %q (aucune attendue) t %q", clients[1], plages[1], debuts[1])
	}
	if clients[2] != "" || plages[2] != "bytes=0-" {
		t.Errorf("sans client=natif : client %q plage %q (inchange attendu)", clients[2], plages[2])
	}
	// Ignore pour le direct et le HLS : retire du lien, le reste recopie tel quel.
	for lecture, suffixe := range map[string]string{
		"/api/v1/live/100.ts":            "/live/100.ts?cap=hevc",
		"/api/v1/live/100.m3u8":          "/live/100.m3u8?cap=hevc",
		"/api/v1/vod/a:1/hls/index.m3u8": "/vod/a:1/hls/index.m3u8?cap=hevc",
	} {
		if u := b.lien(c, lecture, "cap=hevc&client=natif").URL; !strings.HasSuffix(u, suffixe) {
			t.Errorf("%s : %s (client retire attendu)", lecture, u)
		}
	}
	if u := b.lien(c, "/api/v1/live/100.ts", "client=natif").URL; strings.Contains(u, "?") {
		t.Errorf("direct : %s", u)
	}
	// Seul « natif » existe.
	for _, p := range []string{"client=cast", "client=", "client=natif&client=natif", "client=NATIF"} {
		corps, _ := json.Marshal(map[string]string{"lecture": "/api/v1/vod/a:1", "parametres": p})
		if rec := b.requete("POST", "/api/v1/cast/lien", string(corps), avec(c)); rec.Code != 400 {
			t.Errorf("%s : %d (400 attendu)", p, rec.Code)
		}
	}
	// Le direct en .ts n'appelle jamais la lecture des contenus.
	if rec := b.requete("HEAD", b.lien(c, "/api/v1/live/100.ts", "client=natif").URL+"?client=natif", ""); rec.Code != 200 {
		t.Errorf("HEAD .ts : %d", rec.Code)
	}
	l.mu.Lock()
	if len(l.clients) != 3 {
		t.Errorf("le direct a sollicite la lecture des contenus : %v", l.clients)
	}
	l.mu.Unlock()
}

// ---------------------------------------------------------------- CA3 : type MIME

// CA3 : le champ `type` de /cast/lien : video/mp2t pour le .ts, d'apres l'extension du conteneur
// au catalogue pour un contenu natif (film : domain.Film.Extension ; episode : son identifiant),
// MKV pour un natif decale, application/x-mpegURL pour une playlist ; absent sinon. Le flux
// servi porte le meme Content-Type (contenu natif : vod, TestCA3_US48_TypeNatifEgalAuTypeServi).
func TestCA3_US48_TypeDuLien(t *testing.T) {
	b, _, _ := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	for _, cas := range []struct{ lecture, parametres, type_ string }{
		{"/api/v1/live/100.ts", "", "video/mp2t"},
		{"/api/v1/live/100.m3u8", "cap=hevc", "application/x-mpegURL"},
		{"/api/v1/vod/a:1/hls/index.m3u8", "", "application/x-mpegURL"},
		{"/api/v1/vod/a:1", "client=natif", "video/x-matroska"},
		{"/api/v1/vod/a:2", "client=natif", "video/x-msvideo"},
		{"/api/v1/vod/a:9.mp4", "client=natif", "video/mp4"},
		{"/api/v1/vod/a:9.m4v", "client=natif", "video/mp4"},
		{"/api/v1/vod/a:9.ts", "client=natif", "video/mp2t"},
		{"/api/v1/vod/a:2", "client=natif&t=90", "video/x-matroska"},
		{"/api/v1/vod/a:2", "client=natif&t=0", "video/x-msvideo"},
		{"/api/v1/vod/a:3", "client=natif", ""},  // extension inconnue au catalogue
		{"/api/v1/vod/a:42", "client=natif", ""}, // absent du catalogue
		{"/api/v1/vod/a:9.flv", "client=natif", ""},
		{"/api/v1/vod/a:1", "", ""}, // lecture habituelle : la decision depend de la sonde
		{"/api/v1/vod/a:1", "qualite=eco", ""},
	} {
		m := b.lienBrut(c, cas.lecture, cas.parametres)
		got, present := m["type"]
		if cas.type_ == "" && present {
			t.Errorf("%s %s : type %v, absent attendu", cas.lecture, cas.parametres, got)
		}
		if cas.type_ != "" && got != cas.type_ {
			t.Errorf("%s %s : type %v, %q attendu", cas.lecture, cas.parametres, got, cas.type_)
		}
	}
	// Le flux continu sert le type annonce, en GET comme en HEAD.
	l := b.lien(c, "/api/v1/live/100.ts", "")
	if rec := b.requete("HEAD", l.URL, ""); rec.Header().Get("Content-Type") != l.Type {
		t.Errorf("HEAD .ts : %q, %q annonce", rec.Header().Get("Content-Type"), l.Type)
	}
	rep, couper := ouvrirTS(t, b.h, l.URL)
	defer couper()
	if rep.Header.Get("Content-Type") != l.Type {
		t.Errorf("GET .ts : %q, %q annonce", rep.Header.Get("Content-Type"), l.Type)
	}
}

// ---------------------------------------------------------------- CA4 : en-tetes DLNA

const (
	dlnaContenu = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	dlnaDirect  = "DLNA.ORG_OP=00;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
)

// CA4 : sur le .ts et le contenu natif, une requete qui porte getcontentFeatures.dlna.org: 1 recoit
// transferMode.dlna.org: Streaming et contentFeatures.dlna.org (OP=01 pour un fichier a plages,
// OP=00 pour le direct et le flux decale), noms dans la casse DLNA d'usage. Sans la demande, ou
// sur une autre lecture, ou sur une erreur : rien de plus.
func TestCA4_US48_EnTetesDLNA(t *testing.T) {
	b, _, l := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	ts := b.lien(c, "/api/v1/live/100.ts", "").URL
	natif := b.lien(c, "/api/v1/vod/a:1", "client=natif").URL
	decale := b.lien(c, "/api/v1/vod/a:1", "client=natif&t=60").URL
	habituel := b.lien(c, "/api/v1/vod/a:1", "").URL
	hlsVod := b.lien(c, "/api/v1/vod/a:1/hls/index.m3u8", "").URL
	m3u8 := b.lien(c, "/api/v1/live/100.m3u8", "").URL

	verifier := func(quoi string, rec *httptest.ResponseRecorder, attendu string) {
		t.Helper()
		h := rec.Header()
		if attendu == "" {
			for k := range h {
				if strings.Contains(strings.ToLower(k), "dlna") {
					t.Errorf("%s : en-tete DLNA inattendu %s=%v", quoi, k, h[k])
				}
			}
			return
		}
		// Casse exacte : certains televiseurs comparent les noms tels quels.
		if v := enTeteBrut(h, "transferMode.dlna.org"); len(v) != 1 || v[0] != "Streaming" {
			t.Errorf("%s : transferMode.dlna.org = %v (%d)", quoi, h, rec.Code)
		}
		if v := enTeteBrut(h, "contentFeatures.dlna.org"); len(v) != 1 || v[0] != attendu {
			t.Errorf("%s : contentFeatures.dlna.org = %v, %q attendu", quoi, v, attendu)
		}
	}
	verifier("HEAD .ts", b.requete("HEAD", ts, "", dlna), dlnaDirect)
	verifier("HEAD .ts sans demande", b.requete("HEAD", ts, ""), "")
	verifier("GET natif", b.requete("GET", natif, "", dlna), dlnaContenu)
	verifier("HEAD natif", b.requete("HEAD", natif, "", dlna), dlnaContenu)
	verifier("GET natif a plage", b.requete("GET", natif, "", dlna, func(r *http.Request) { r.Header.Set("Range", "bytes=0-9") }), dlnaContenu)
	verifier("GET natif decale", b.requete("GET", decale, "", dlna), dlnaDirect)
	verifier("GET natif sans demande", b.requete("GET", natif, ""), "")
	verifier("GET natif, demande a 0", b.requete("GET", natif, "", func(r *http.Request) { r.Header.Set("getcontentFeatures.dlna.org", "0") }), "")
	verifier("GET contenu habituel", b.requete("GET", habituel, "", dlna), "")
	verifier("GET playlist HLS du contenu", b.requete("GET", hlsVod, "", dlna), "")
	verifier("GET playlist du direct", b.requete("GET", m3u8, "", dlna), "")
	// Une erreur part sans en-tete DLNA (le televiseur ne doit pas la prendre pour un flux).
	l.mu.Lock()
	l.err = domain.ErrNonTrouve
	l.mu.Unlock()
	rec := b.requete("GET", natif, "", dlna)
	if rec.Code < 400 {
		t.Fatalf("erreur attendue : %d", rec.Code)
	}
	verifier("erreur natif", rec, "")

	// GET du flux continu par un vrai serveur.
	rep, couper := ouvrirTS(t, b.h, ts, dlna)
	defer couper()
	if rep.Header.Get("transferMode.dlna.org") != "Streaming" || rep.Header.Get("contentFeatures.dlna.org") != dlnaDirect {
		t.Errorf("GET .ts : %v", rep.Header)
	}
	if len(lireSegments(t, rep, 2)) != 2 {
		t.Error("le flux continu doit suivre ses en-tetes DLNA")
	}
}

// ---------------------------------------------------------------- CA5 : HEAD sans fournisseur

// CA5 : HEAD sur /cast/<jeton>/live/<chaine>.ts repond 200, Content-Type et en-tetes DLNA, SANS
// connexion au fournisseur : le VRAI relais devant le faux fournisseur ne voit aucune requete
// (ni playlist, ni segment, ni bail pris), aucune fin de lecture n'est signalee.
func TestCA5_US48_HEADSurLeTSSansFournisseur(t *testing.T) {
	b := nouveauBancCast(t, nil)
	c := b.connecte("alice", false)
	l := b.lien(c, "/api/v1/live/100.ts", "")
	for i := 0; i < 3; i++ { // un televiseur sonde souvent plusieurs fois
		rec := b.requete("HEAD", l.URL, "", dlna, borne(t))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "video/mp2t" || rec.Body.Len() != 0 {
			t.Fatalf("HEAD : %d %q, corps de %d octets (vide attendu)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
		if enTeteBrut(rec.Header(), "contentFeatures.dlna.org") == nil || enTeteBrut(rec.Header(), "transferMode.dlna.org") == nil {
			t.Errorf("HEAD : en-tetes DLNA absents : %v", rec.Header())
		}
	}
	if n := b.playlists.Load() + b.segments.Load(); n != 0 {
		t.Errorf("le fournisseur a recu %d requete(s) pour un HEAD", n)
	}
	if v := b.baux.vues(); len(v) != 0 {
		t.Errorf("place prise chez le fournisseur pour un HEAD : %v", v)
	}
	// Temoin : le GET, lui, va bien chez le fournisseur (le banc voit donc ses requetes).
	rep, couper := ouvrirTS(t, b.h, l.URL)
	defer couper()
	if rep.StatusCode != 200 {
		t.Fatalf("GET : %d", rep.StatusCode)
	}
	attendreQue(t, func() bool { return b.playlists.Load() > 0 }, "le GET lit la playlist du fournisseur")
}

// ---------------------------------------------------------------- CA6 : metriques

// CA6 : cast_liens_total{type} distingue live, live_ts, vod, vod_natif ; cast_flux_total{type=live_ts}
// compte les flux continus partis vers un televiseur.
func TestCA6_US48_Metriques(t *testing.T) {
	b, _, _ := nouveauBancDLNA(t)
	c := b.connecte("alice", false)
	b.lien(c, "/api/v1/live/100.m3u8", "")
	ts := b.lien(c, "/api/v1/live/100.ts", "")
	b.lien(c, "/api/v1/vod/a:1", "")
	b.lien(c, "/api/v1/vod/a:1", "client=natif")
	b.lien(c, "/api/v1/vod/a:1/hls/index.m3u8", "client=natif")
	rep, couper := ouvrirTS(t, b.h, ts.URL)
	lireSegments(t, rep, 1)
	couper()
	vus := map[string]int{}
	flux := 0
	for _, m := range b.inst.Mesures() {
		switch m.Nom {
		case "cast_liens_total":
			vus[m.Etiquettes["type"]]++
		case "cast_flux_total":
			if m.Etiquettes["type"] == "live_ts" {
				flux++
			}
		}
	}
	if vus["live"] != 1 || vus["live_ts"] != 1 || vus["vod"] != 2 || vus["vod_natif"] != 1 || len(vus) != 4 {
		t.Errorf("cast_liens_total : %v", vus)
	}
	if flux != 1 {
		t.Errorf("cast_flux_total{type=live_ts} : %d", flux)
	}
	if !strings.Contains(b.journal.String(), "genre=vod_natif") {
		t.Errorf("journal : %s", b.journal.String())
	}
}

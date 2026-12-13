package api

import "testing"

// Lecture HLS d'un film par lien signe (AirPlay) : le lien mene a la playlist, et la playlist
// comme ses segments relevent de la meme ressource ; rien d'autre sous /hls/.
func TestCastCheminsHLS(t *testing.T) {
	c, ok := ressourceCast(Prefixe + "/vod/iptva:1417047.mkv/hls/index.m3u8")
	if !ok || c.ressource != "vod:iptva:1417047.mkv" || c.chemin != "vod/iptva:1417047.mkv/hls/index.m3u8" || !c.hls {
		t.Errorf("lien HLS : %+v %v", c, ok)
	}
	if _, ok := ressourceCast(Prefixe + "/vod/iptva:1/hls/seg00000.m4s"); ok {
		t.Error("un lien ne s'emet que pour la playlist")
	}
	for _, chemin := range []string{"vod/iptva:1/hls/index.m3u8", "vod/iptva:1/hls/init.mp4", "vod/iptva:1/hls/seg00042.m4s", "vod/iptva:1/hls/seg00042.ts", "vod/iptva:1"} {
		if r, ok := ressourceDuChemin(chemin); !ok || r != "vod:iptva:1" {
			t.Errorf("%s : %q %v", chemin, r, ok)
		}
	}
	for _, chemin := range []string{"vod/iptva:1/hls/../x", "vod/iptva:1/hls/", "vod/iptva:1/hls/seg1.m4s", "vod/iptva:1/autre/index.m3u8"} {
		if _, ok := ressourceDuChemin(chemin); ok {
			t.Errorf("%s accepte", chemin)
		}
	}
}

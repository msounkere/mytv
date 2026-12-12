package vod

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"mytv/internal/domain"
)

// ouverture : un contenu pret a etre servi. La source est choisie (fichier prepare,
// fournisseur ou replay), la place chez le fournisseur est tenue (bail renouvele) et la
// decision est prise. fermer rend tout cela ; le bail lui-meme est rendu par sortir.
type ouverture struct {
	src         domain.SourceOctets
	url         string
	local       string
	dec         domain.Decision
	info        infosLecture
	sonde       *domain.Sonde
	t           time.Duration // position dans la source (replay : reste dans la minute demandee)
	modeAffiche domain.Mode
	fermetures  []func()
}

func (o *ouverture) fermer() {
	for i := len(o.fermetures) - 1; i >= 0; i-- {
		o.fermetures[i]()
	}
	o.fermetures = nil
}

// ouvrir est la partie commune de Servir (flux progressif) et de la lecture HLS : source,
// bail, sonde et decision. `decider` juge la sonde (Decideur pour un navigateur ; la lecture
// HLS tient compte des capacites annoncees). En cas d'erreur tout est deja rendu.
func (s *Service) ouvrir(ctx context.Context, req *http.Request, m *media, session string, l *lecture, t time.Duration,
	ecoDemande bool, decider domain.Decideur) (o *ouverture, err error) {
	o = &ouverture{t: t}
	ouv := o // « return nil, err » remet o a nil avant le defer
	defer func() {
		if err != nil {
			ouv.fermer()
		}
	}()
	// Fichier prepare d'avance (US-42 CA5) : source locale, ni fournisseur ni bail. Le
	// fichier reste verrouille (jamais efface) jusqu'a la fin de la lecture.
	if s.dep.Prepares != nil && m.replay == nil {
		if chemin, liberer, ok := s.dep.Prepares.Pret(m.id); ok {
			o.fermetures = append(o.fermetures, liberer)
			o.local, o.src = chemin, sourceLocale(chemin)
		}
	}
	if o.local == "" {
		// Le bail d'abord : la sonde elle-meme occupe la connexion du fournisseur.
		bail, err := s.dep.Baux.Acquerir(ctx, m.fid, session, string(m.id))
		if err != nil {
			s.inst.Compter("vod_erreurs_total", 1, "cause", "bail")
			return nil, err
		}
		l.bail = bail
		o.fermetures = append(o.fermetures, s.renouveler(ctx, bail))
		if m.replay == nil {
			o.url = m.url()
			o.src = s.sourceAmont(m, o.url)
		}
	}
	var sonde *domain.Sonde
	var dec domain.Decision
	brut := false
	if m.replay != nil {
		// Replay : flux MPEG-TS sans index ni taille, que la sonde ne saurait pas lire sans
		// tenir la connexion. Video recopiee (h264 sur les chaines essayees), audio toujours
		// converti en AAC (AC3/EAC3 frequents sur les chaines TNT HD) : lisible partout pour le
		// prix d'un encodage audio. La position se regle en redemandant a la bonne minute.
		var reste time.Duration
		o.url, reste, err = m.replay.adresse(ctx, t)
		if err != nil {
			return nil, err
		}
		o.src = s.sourceReplay(m, o.url)
		if req.Method == http.MethodHead {
			// Le HEAD est ce que lit l'interface (un <video> ne voit pas les erreurs) : il doit
			// dire si le fournisseur sert vraiment ce replay. Un octet suffit, la place est tenue.
			if err := sondeReplay(ctx, o.src); err != nil {
				return nil, err
			}
		}
		sonde = &domain.Sonde{Duree: time.Duration(m.replay.minutes) * time.Minute}
		dec = domain.Decision{Mode: domain.ModeAudioConverti, Raison: "replay : video recopiee, audio converti en AAC"}
		o.t = reste
	} else if clientNatif(req) {
		// Box IPTV (lot 11, couche Xtream) : elle lit MKV, HEVC, EAC3... Ni sonde (qui tiendrait
		// la connexion pour rien) ni conversion : le fichier est relaye tel quel, Range compris.
		sonde = &domain.Sonde{}
		dec = domain.Decision{Mode: domain.ModeDirect, Raison: "lecteur natif : fichier relaye tel quel"}
		if t > 0 {
			// Reprise a une position (« En cours » de la box) : un fichier relaye ne peut pas
			// commencer au milieu ; ffmpeg saute a la position et recopie tout en MKV.
			dec = domain.Decision{Mode: domain.ModeRemux, Raison: "lecteur natif : reprise a la position, flux recopies en MKV"}
		}
		brut = true
		s.inst.Compter("vod_relais_natif_total", 1)
	} else {
		sonde, err = s.dep.Sondeur.Sonder(ctx, string(m.id), o.src)
		if err != nil {
			s.inst.Compter("vod_erreurs_total", 1, "cause", "sonde")
			return nil, err
		}
		dec, err = decider(sonde)
	}
	if err != nil && s.hevcBrutDemande(req, err) {
		// Un televiseur ou un Chromecast lit souvent le HEVC que le navigateur refuse :
		// le fichier est servi tel quel, sans jugement, sur demande explicite du client.
		dec, err, brut = domain.Decision{Mode: domain.ModeDirect, Raison: "hevc servi tel quel (client cast)"}, nil, true
		s.inst.Compter("vod_relais_brut_hevc_total", 1)
	}
	if err != nil {
		s.inst.Compter("vod_erreurs_total", 1, "cause", "non_lisible")
		return nil, err
	}
	// Mode economie (US-38) : la video est reencodee a la cible quel que soit le mode decide (un
	// mp4 lisible compris : c'est le debit qu'on reduit). Sans cible configuree ou sans lanceur
	// capable, la demande est ignoree : jamais un echec pour un parametre d'aisance.
	_, lanceurCapable := s.dep.Lanceur.(lanceurEco)
	eco := ecoDemande && !brut && s.r.Eco.Active() && lanceurCapable
	o.modeAffiche = dec.Mode
	if eco {
		o.modeAffiche = modeEco
		dec.Raison = fmt.Sprintf("mode economie demande : video reencodee en h264 %dp a %d kbit/s (%s)", s.r.Eco.Hauteur, s.r.Eco.DebitKbps, dec.Raison)
	}
	s.fixerMode(l, o.modeAffiche)
	s.inst.Evenement("vod:decision", dec.Raison)
	s.inst.Compter("vod_lectures_total", 1, "mode", string(o.modeAffiche))
	source := "fournisseur"
	if o.local != "" {
		source = "prepare"
		s.inst.Compter("vod_lectures_preparees_total", 1)
	}
	s.log.Info("lecture de film", "film", string(m.id), "mode", string(o.modeAffiche), "debut_s", int(o.t.Seconds()), "source", source, "raison", dec.Raison)
	o.dec, o.sonde = dec, sonde
	o.info = infosLecture{mode: dec.Mode, duree: sonde.Duree, brut: brut, eco: eco, local: o.local != "",
		hevc: strings.EqualFold(sonde.CodecVideo, "hevc") || strings.EqualFold(sonde.CodecVideo, "h265"),
		aac:  strings.EqualFold(sonde.CodecAudio, "aac"), replay: m.replay != nil, natif: clientNatif(req) && m.replay == nil}
	return o, nil
}

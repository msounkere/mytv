package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"mytv/internal/baux"
	"mytv/internal/domain"
	"mytv/internal/occupation"
)

// patience : la patience sur 407 est partagee avec vod (paquet baux).
func (r *Relais) patience() baux.Patience {
	p := baux.PatienceDepuisConfig(r.opt.Bail, r.opt.Horloge)
	p.Apres, p.Aleatoire = r.opt.Apres, r.opt.Aleatoire
	return p
}

// demande identifie, pour le diagnostic d'occupation, la lecture d'une chaine par une session.
func (r *Relais) demande(ctx context.Context, chaine string) occupation.Demande {
	session, _ := ctx.Value(cleSession{}).(string)
	return occupation.Demande{Fournisseur: r.opt.Fournisseur.ID(), Session: session, Ressource: chaine, Direct: true}
}

// requete fait UNE requete amont, bornee par le semaphore (le fournisseur n'a
// qu'une connexion) et par un delai qui couvre aussi la lecture du corps. `fin`
// libere les deux : l'appelant doit l'appeler apres avoir ferme le corps.
func (r *Relais) requete(ctx context.Context, cible string, entetes http.Header, delai time.Duration) (*http.Response, context.CancelFunc, error) {
	// L'attente d'une place dans le semaphore est bornee elle aussi (par le meme delai) :
	// sans borne, une requete attendait tant que le CLIENT restait la. Test reel du
	// 2026-11-19 : un segment est reste sans reponse 7 min pendant que le fournisseur
	// refusait une autre session. Un lecteur abandonne au bout de ~15 s et redemande ;
	// mieux vaut lui repondre une erreur qu'il sait traiter.
	attente := time.NewTimer(delai)
	select {
	case r.amont <- struct{}{}:
		attente.Stop()
	case <-ctx.Done():
		attente.Stop()
		return nil, nil, ctx.Err()
	case <-attente.C:
		r.inst.Compter("live_amont_file_saturee_total", 1)
		r.journal.Warn("file des requetes amont saturee", "occupees", len(r.amont), "capacite", cap(r.amont), "attente_ms", delai.Milliseconds())
		return nil, nil, fmt.Errorf("%w : file des requetes amont saturee depuis %s", domain.ErrAmont, delai)
	}
	ctx2, annuler := context.WithTimeout(ctx, delai)
	rep, err := r.opt.Fournisseur.Requete(ctx2, cible, entetes)
	if err != nil {
		annuler()
		<-r.amont
		return nil, nil, err
	}
	return rep, func() { annuler(); <-r.amont }, nil
}

// errSemaphorePlein : requeteFacultative n'a pas trouve de place libre (voir ci-dessous).
var errSemaphorePlein = errors.New("semaphore amont : pas de place libre pour une requete facultative")

// requeteFacultative est requete pour un travail qui peut renoncer (anticipation) : elle ne
// prend une place du semaphore que si elle est libre tout de suite ET qu'il en reste au moins
// une apres elle, pour qu'une playlist ou un segment demande par le lecteur n'attende jamais
// derriere elle. Sinon errSemaphorePlein, sans rien demander au fournisseur.
func (r *Relais) requeteFacultative(ctx context.Context, cible string, entetes http.Header, delai time.Duration) (*http.Response, context.CancelFunc, error) {
	select {
	case r.amont <- struct{}{}:
	default:
		return nil, nil, errSemaphorePlein
	}
	if len(r.amont) >= cap(r.amont) {
		// On a pris la derniere : on la rend (un lecteur bloque a cet instant repart aussitot).
		<-r.amont
		return nil, nil, errSemaphorePlein
	}
	ctx2, annuler := context.WithTimeout(ctx, delai)
	rep, err := r.opt.Fournisseur.Requete(ctx2, cible, entetes)
	if err != nil {
		annuler()
		<-r.amont
		return nil, nil, err
	}
	return rep, func() { annuler(); <-r.amont }, nil
}

// attendre dort `d` ou jusqu'a l'annulation du contexte.
func attendre(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// avecEssais execute `essai` jusqu'a `essais` fois (pause `attenteEssais` entre deux).
//
// Deux cas ne comptent pas comme un echec ordinaire :
//   - identifiants refuses ou contenu introuvable : un deuxieme essai ne sera pas
//     meilleur, on renonce tout de suite ;
//   - 407 (la place du fournisseur est encore gardee apres un zapping, ~100 s) :
//     on PATIENTE jusqu'a bail.patience_max, sans consommer d'essai, en espacant de plus en
//     plus les requetes (bail.reessai, double a chaque refus, plafond bail.reessai_max) pour ne
//     pas marteler le fournisseur, et on renouvelle le bail pour ne pas le perdre en attendant.
//
// Au deuxieme refus d'une meme demande, le 407 « persiste » : l'occupation du compte est
// diagnostiquee (une lecture de user_info, mise en cache). Patience epuisee, l'erreur rendue
// porte cette classification (occupation.ErrOccupe) pour que la reponse 503 la nomme.
func (r *Relais) avecEssais(ctx context.Context, chaine string, essais int, renouveler func(), essai func(ctx context.Context) error) error {
	return r.avecEssaisPatience(ctx, chaine, essais, r.patience(), renouveler, essai)
}

// patienceSegment : la patience des segments est bornee par bail.patience_segment (voir routeSegment).
func (r *Relais) patienceSegment() baux.Patience {
	p := r.patience()
	if ps := r.opt.Bail.PatienceSegment.Std(); ps > 0 && ps < p.Max {
		p.Max = ps
	}
	return p
}

// avecEssaisPatience : avecEssais avec une patience 407 donnee.
func (r *Relais) avecEssaisPatience(ctx context.Context, chaine string, essais int, p baux.Patience, renouveler func(), essai func(ctx context.Context) error) error {
	debut, ok := ctx.Value(cleDebut{}).(time.Time)
	if !ok {
		debut = r.opt.Horloge()
	}
	d := r.demande(ctx, chaine)
	refus := 0
	classe := occupation.Occupe
	for tentative := 1; ; {
		err := essai(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case errors.Is(err, domain.ErrIdentifiants), errors.Is(err, domain.ErrIntrouvable):
			return err
		case errors.Is(err, domain.ErrRefuseConnexions):
			refus++
			switch refus {
			case 1:
				r.opt.Occupation.Refus(d, "407") // coupure en pleine lecture ? (journal, metrique)
			case 2:
				classe = r.opt.Occupation.Diagnostiquer(ctx, d)
			}
			if e := p.Attendre(ctx, debut, err, refus-1, func() {
				r.st.incrementer(&r.st.patiences)
				r.inst.Compter("live_patiences_407_total", 1)
				if renouveler != nil {
					renouveler()
				}
			}); e != nil {
				if e == err { // patience epuisee (et non contexte annule)
					return &occupation.ErrOccupe{Classe: classe, Err: err}
				}
				return e
			}
			continue
		}
		if tentative >= essais {
			return err
		}
		tentative++
		r.st.incrementer(&r.st.essais)
		r.inst.Compter("live_nouveaux_essais_total", 1)
		if e := attendre(ctx, r.opt.Reseau.AttenteEssais.Std()); e != nil {
			return e
		}
	}
}

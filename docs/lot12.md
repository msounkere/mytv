# Lot 12 — App Android mytv : envoyer la lecture vers les televiseurs (DLNA, Cast)

Demande (13/12/2026) : depuis le telephone, « Lire sur la TV » comme AirPlay, vers les LG, Samsung
et Android TV de la maison. Le navigateur ne sait parler qu'AirPlay (Safari) ou Cast (Chrome) : une
page web ne peut ni chercher les televiseurs sur le Wi-Fi ni leur parler. Il faut une app.

## Decisions (prises le 13/12, l'utilisateur a delegue les choix)

- **Capacitor 9** (iPhone possible plus tard sur la meme base). Recherches : Tauri 2 moins mur sur
  mobile, Hotwire Native suppose Turbo/Stimulus, Flutter imposerait de reecrire mytv-ui (29 000 lignes).
- **L'app charge l'interface servie par mytv** (`server.url = https://mytv.msocasa.com`) : elle est a
  jour a chaque version de l'interface sans republier l'APK, et reste sur la MEME origine que l'API
  (cookie de session, aucun CORS, aucun changement d'authentification). Capacitor presente ce mode comme
  un outil de developpement ; on l'assume : app privee installee a la main, pas de boutique. Page locale
  `natif-web/erreur.html` si le serveur est injoignable.
- **Android d'abord, appareils recents** : `minSdk 26`, `targetSdk 37` (Android 17) : la permission
  d'execution `ACCESS_LOCAL_NETWORK` est OBLIGATOIRE pour SSDP/mDNS (sinon EPERM ou delais).
- **Protocoles** : DLNA/UPnP (LG, Samsung : tous les televiseurs de la maison) puis Google Cast
  (Android TV, Chromecast, LG 2024+), recepteur par defaut de Google (CC1AD845, aucune app recepteur).
  AirPlay depuis Android : aucune bibliotheque maintenue (protocole non documente) -> hors lot ;
  sur iPhone, Safari le fait deja. Pilotage webOS natif (LG) : piste ulterieure.
- **Formats envoyes au televiseur** : le HLS par DLNA est peu fiable (LG surtout). Pour DLNA : le direct
  en **MPEG-TS continu** (le moteur du lot 11, eprouve sur la box), les films **tels quels** (client
  natif : MKV/HEVC/EAC3 decodes par le televiseur, Range, aucune conversion). Pour Cast : le HLS du lot 8.
- **Toujours UNE seule connexion fournisseur** : le televiseur lit au nom de la session du telephone
  (lien signe, lot 8) ; le telephone n'ouvre AUCUN flux pendant la diffusion.
- Hors lot : lecteur natif (ExoPlayer) dans l'app pour lire sans conversion sur le telephone ; iPhone ;
  AirPlay depuis Android ; app installee sur le televiseur.

Regles inchangees : docs/processus.md, CA numerotes couverts par de VRAIS tests (commentaire « CAn »),
verification par mutation pour les CA serveur, jamais de contact avec le vrai fournisseur ni la
production, jamais de secret lu ou affiche. Le coordinateur fusionne, publie et installe.

## US-48 — Serveur : liens signes « natifs » pour les televiseurs DLNA (Go, codeur c12-a)

- CA1 `POST /api/v1/cast/lien` accepte aussi `lecture = /api/v1/live/<chaine>.ts` : lien
  `/api/v1/cast/<jeton>/live/<chaine>.ts`, ressource `live:<chaine>` (meme jeton, memes controles que
  `.m3u8`). `GET` sert un **MPEG-TS continu** par le moteur du lot 11 (`xtreamLiveTS`, a factoriser pour
  prendre une session mytv plutot qu'une session Xtream ; la box ne doit rien perdre : ses tests restent
  verts). `ressourceDuChemin` reconnait `live/<chaine>.ts`.
- CA2 `parametres` accepte `client=natif` : pour un contenu (`/vod/<id>`), la requete signee est servie
  avec `X-Mytv-Client: natif` (fichier tel quel, `Range`/206, aucune conversion, comme `/movie` Xtream),
  `t=` restant possible (flux decale fabrique, sans Range). Ignore pour le direct.
- CA3 La reponse de `/cast/lien` porte en plus `type` (type MIME) quand il est connu :
  `video/mp2t` pour `.ts` ; pour un contenu en client natif, d'apres l'extension du conteneur au
  catalogue (`mkv` -> `video/x-matroska`, `mp4`/`m4v` -> `video/mp4`, `avi` -> `video/x-msvideo`,
  `ts` -> `video/mp2t`) ; `application/x-mpegURL` pour un `.m3u8`. Absent sinon. Les reponses servies
  portent le meme `Content-Type`.
- CA4 En-tetes DLNA : sur `/cast/...` (`.ts` et contenu natif), si la requete porte
  `getcontentFeatures.dlna.org: 1`, repondre `transferMode.dlna.org: Streaming` et
  `contentFeatures.dlna.org` : `DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000`
  pour un contenu (plages d'octets), `DLNA.ORG_OP=00;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000`
  pour le direct. Sans l'en-tete de demande : rien de plus (les autres clients ne changent pas).
- CA5 `HEAD` sur `/cast/<jeton>/live/<chaine>.ts` repond 200 avec `Content-Type` et les en-tetes DLNA
  SANS ouvrir de connexion chez le fournisseur (beaucoup de televiseurs sondent par HEAD avant de lire) ;
  test : le faux fournisseur ne voit aucune requete.
- CA6 Contrat et exploitation : `docs/openapi.yaml` (cast : `.ts`, `client=natif`, champ `type`),
  `docs/exploitation.md` (DLNA : ce que voit le televiseur), table des routes de `api_test.go`, metrique
  `cast_liens_total{type=live_ts|vod_natif|...}`. `gofmt -l`, `go vet ./...`, `staticcheck ./...`,
  `go test -race ./...` verts ; mutations rapportees pour CA1 (ressource etrangere sur `.ts`), CA4, CA5.

## US-49 — App Android : coquille Capacitor et module natif « MytvDiffusion » (Kotlin, codeur and-1)

Squelette deja commite (mytv-ui, branche `lot12-base`) : `capacitor.config.ts`, `android/`, `natif-web/`.
Le CLI Capacitor 9 exige Node 24 (`~/outils/node24` sur l'atelier ; `actions/setup-node` 24 en CI).

- CA1 Coquille : `appId com.msocasa.mytv`, nom « mytv », icone simple, `minSdk 26`, `targetSdk 37`.
  Navigation limitee a `mytv.msocasa.com` (tout autre lien s'ouvre dans le navigateur du telephone).
  Le pont Capacitor ne sert que cette origine. Page `erreur.html` hors ligne. Ecran allume pendant une
  lecture locale (pas pendant une diffusion). Retour Android = retour de l'interface (historique).
- CA2 Module `MytvDiffusion` (plugin Capacitor local, Kotlin) — CONTRAT partage avec US-50 :
  ```ts
  type Protocole = 'dlna' | 'cast'
  interface Appareil { id: string; nom: string; protocole: Protocole; modele?: string;
    formats?: string[] }               // DLNA : types MIME annonces (GetProtocolInfo, Sink)
  interface EtatAppareil { appareil: string; etat: 'connexion'|'lecture'|'pause'|'chargement'|'arret'|'erreur';
    position?: number; duree?: number; volume?: number; message?: string }   // secondes, volume 0..100
  chercher(): Promise<{ appareils: Appareil[] }>   // lance/relance la recherche (permission demandee ici)
  arreterRecherche(): Promise<void>
  lire(o: { appareil: string; url: string; type: string; titre: string; direct: boolean;
    position?: number }): Promise<void>            // url ABSOLUE (lien signe), type = champ `type` du lien
  commande(o: { action: 'lecture'|'pause'|'stop'|'aller'; position?: number }): Promise<void>
  volume(o: { niveau: number }): Promise<void>
  addListener('appareils', (e: { appareils: Appareil[] }) => void)
  addListener('etat', (e: EtatAppareil) => void)   // ~1 s pendant une diffusion
  ```
  Refus explicites (rejets avec `code`) : `permission_refusee`, `appareil_introuvable`, `format_refuse`
  (le televiseur repond 714/415 ou equivalent), `reseau`.
- CA3 DLNA (implementation maison, Kotlin pur, sans Cling ni jUPnP) : SSDP `M-SEARCH`
  `urn:schemas-upnp-org:device:MediaRenderer:1` (avec `WifiManager.MulticastLock`), lecture de la
  description (nom, modele, `controlURL` de AVTransport, RenderingControl, ConnectionManager),
  `GetProtocolInfo`, `SetAVTransportURI` avec DIDL-Lite (titre, `res protocolInfo="http-get:*:<type>:DLNA.ORG_OP=..;DLNA.ORG_FLAGS=.."`,
  echappement XML correct), `Play`, `Pause`, `Stop`, `Seek REL_TIME`, `GetTransportInfo`,
  `GetPositionInfo` (sondage 1 s), `SetVolume`/`GetVolume`. Tests JUnit (JVM) contre un FAUX renderer
  HTTP/SOAP : analyse SSDP et description, enveloppes SOAP, DIDL (titre avec `&<>"'` et accents),
  traduction des etats et des erreurs UPnP.
- CA4 Cast : `play-services-cast-framework`, recepteur par defaut, decouverte par MediaRouter (appareils
  fusionnes dans `appareils`), `lire` charge le lien (HLS `application/x-mpegURL`, `streamType` LIVE pour
  le direct, BUFFERED + position pour un film), commandes et etats par `RemoteMediaClient`.
- CA5 Permission reseau local : declaree, demandee au premier `chercher()` sur Android 17+, refus
  rendu par `permission_refusee` (l'interface explique ou l'activer). `CHANGE_WIFI_MULTICAST_STATE`,
  `ACCESS_WIFI_STATE`, `INTERNET`.
- CA6 CI (`.github/workflows/ci.yml`, job `android`) : JDK 21, Node 24, `npx cap sync android`,
  `./gradlew testDebugUnitTest assembleRelease`. Signature : si les secrets `MYTV_ANDROID_KEYSTORE_B64`,
  `MYTV_ANDROID_KEYSTORE_PASS`, `MYTV_ANDROID_KEY_ALIAS` existent, APK signe (PKCS12) ; sinon APK non
  signe (`mytv-android-non-signe.apk`) et script `android/signer.sh` (apksigner, cle locale) pour le
  signer sur l'atelier. Sur `main`, l'APK est joint a la version publiee. `versionCode` = numero
  d'execution, `versionName` = etiquette de la version.

## US-50 — Interface : « Lire sur… » et telecommande dans l'app (SolidJS, codeur ui-9)

- CA1 `src/lib/natif.ts` : `registerPlugin('MytvDiffusion')` selon le contrat US-49 CA2,
  `natifDisponible()` vrai seulement dans l'app (`Capacitor.isNativePlatform()`). Hors de l'app, RIEN ne
  change (navigateur : Remote Playback/AirPlay du lot 8) ; le bundle web reste sans secret (test:dist).
- CA2 Dans l'app, « Diffuser » ouvre une liste des televiseurs trouves (nom, DLNA/Cast), recherche
  relancee a l'ouverture, etat « recherche… », message clair si la permission est refusee ou si rien
  n'est trouve (« meme Wi-Fi que le televiseur ? »).
- CA3 Lien selon le protocole (fonction pure testee) : DLNA direct -> `lecture=/api/v1/live/<c>.ts` ;
  DLNA film -> `/api/v1/vod/<id>` avec `client=natif` (+ `t=` position atteinte) ; Cast -> comme le
  lot 8 (HLS, capacites du televiseur). Puis `lire({ url: lienAbsolu(url), type, titre, direct, position })`.
- CA4 UN SEUL FLUX : avant `lire`, la lecture locale est arretee et detachee (aucune requete de flux
  depuis la WebView pendant la diffusion) ; test e2e : le faux serveur voit UNE demande de lien et
  AUCUNE requete de flux du navigateur.
- CA5 Telecommande a la place de l'image pendant la diffusion : titre, televiseur, etat, position/duree
  avec barre de deplacement (films), lecture/pause, -30 s/+30 s, volume -/+, « Arreter ». Zapping en
  direct : nouvelle chaine = nouveau lien + `lire` sur le MEME televiseur. « Arreter » : `stop` puis
  retour a la lecture locale a la position atteinte (films). Position des films enregistree dans
  l'historique (Reprendre) a partir des evenements `etat`.
- CA6 Telemetrie `diffusion:debut` / `diffusion:fin` avec `protocole` (dlna/cast/remote), jamais le
  lien ni le jeton. Tests : unitaires (liens, traduction des etats), e2e avec un plugin FACTICE injecte
  (`window.Capacitor` simule, appareils et etats programmes) contre le faux serveur. `tsc`,
  `test:unit`, `build`, `test:dist`, e2e verts.

Ordre : les trois US en parallele contre ce contrat ; fusion US-48 (serveur) puis US-49 + US-50 (meme
depot mytv-ui). Recette reelle par l'utilisateur : installer l'APK, puis LG et Samsung en DLNA.

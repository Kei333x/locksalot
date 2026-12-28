package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
)

// English is the language of the source: every text is written in English and translated only
// where it is shown. The window does it with ui/it.js, messages of the engine included; the few
// texts drawn by Windows (tray, message boxes, folder dialog) go through tr.

// langItalian is the only value of Settings.Language besides "", which is English.
const langItalian = "it"

var italianUI atomic.Bool

func setLanguage(code string) { italianUI.Store(code == langItalian) }

// savedLanguage reads the language alone, for the messages that come before the engine exists. It
// changes nothing on disk: a damaged file is left to loadSettings.
func savedLanguage(st *store) string {
	var s struct {
		Language string `json:"language"`
	}
	b, err := os.ReadFile(st.settingsPath())
	if err != nil || json.Unmarshal(b, &s) != nil {
		return ""
	}
	return s.Language
}

// localizedPage tells the page its language, so it starts in the right one. It does not ask the
// engine, which holds its lock while the client restarts.
func localizedPage(page []byte) []byte {
	if !italianUI.Load() {
		return page
	}
	return bytes.Replace(page, []byte(`<html lang="en">`), []byte(`<html lang="it">`), 1)
}

// tr translates a text drawn by Windows. After a known prefix ending in ": " it goes on with the
// rest; what it does not know, such as an error from Windows, stays as it is.
func tr(s string) string {
	if !italianUI.Load() {
		return s
	}
	if t, ok := italian[s]; ok {
		return t
	}
	if head, rest, ok := strings.Cut(s, ": "); ok {
		if t, ok := italian[head+": "]; ok {
			return t + tr(rest)
		}
	}
	return s
}

var italian = map[string]string{
	"Open Locksalot": "Apri Locksalot",
	"Exit":           "Esci",
	"Locksalot is still running in the system tray. To quit, choose Exit from the icon's menu.": "Locksalot è ancora attivo nell'area di notifica. Per chiuderlo, scegli Esci dal menu dell'icona.",

	"Choose the download folder": "Scegli la cartella dei download",

	"The GOPPROF environment variable is set: Locksalot will not start, because it would give every program on this computer unprotected access to diagnostics. Remove the variable and start Locksalot again.": "La variabile d'ambiente GOPPROF è impostata: Locksalot non si avvia, perché darebbe a ogni programma di questo computer accesso libero ai dati di diagnostica. Rimuovi la variabile e riavvia Locksalot.",
	"SirThor, the earlier version of this app, is still running. Choose Exit from its tray icon, then start Locksalot again: it takes over your settings and torrents.":                                         "SirThor, la versione precedente di questa app, è ancora in esecuzione. Scegli Exit dalla sua icona nell'area di notifica, poi riavvia Locksalot: riprenderà le tue impostazioni e i tuoi torrent.",
	"Locksalot is already running but does not answer. Close it from its tray icon and try again. If another copy of Locksalot is open, from a different folder, use that one.":                                 "Locksalot è già in esecuzione ma non risponde. Chiudilo dalla sua icona nell'area di notifica e riprova. Se è aperta un'altra copia di Locksalot, da una cartella diversa, usa quella.",
	"Cannot open the window: Locksalot needs the Microsoft Edge WebView2 Runtime (already included in Windows 11).":                                                                                             "Impossibile aprire la finestra: Locksalot ha bisogno di Microsoft Edge WebView2 Runtime (già incluso in Windows 11).",

	"Data folder not available: ":        "Cartella dei dati non disponibile: ",
	"Could not start the local server: ": "Impossibile avviare il server locale: ",
	"The magnet link was not added: ":    "Il link magnet non è stato aggiunto: ",

	"invalid magnet link: ":                     "link magnet non valido: ",
	"magnet link too long":                      "link magnet troppo lungo",
	"not a magnet link":                         "non è un link magnet",
	"invalid request":                           "richiesta non valida",
	"too many pending requests":                 "troppe richieste in attesa",
	"the magnet link has no v1 infohash (btih)": "il link magnet non ha un infohash v1 (btih)",
}

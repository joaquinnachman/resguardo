package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Acción al conectar un disco: cuando aparece un disco que una tarea usa como
// origen o destino, la tarea copia sola, muestra la vista previa o pregunta.

type ConnectAsk struct {
	ID     string    `json:"id"`
	TaskID string    `json:"taskId"`
	Task   string    `json:"task"`
	Kind   string    `json:"kind"` // comparar | preguntar | sincronizar | frenada | espacio
	Drive  string    `json:"drive"`
	Count  int       `json:"count,omitempty"` // sincronizar: cuántos cambios esperan respuesta
	At     time.Time `json:"at"`
}

// AddAsk deja una pregunta para la ventana (reemplaza otra de la misma tarea y
// el mismo tipo) y la abre si está cerrada.
func (e *Engine) AddAsk(a ConnectAsk) {
	a.ID = fmt.Sprintf("%d", time.Now().UnixNano())
	a.At = time.Now()
	e.mu.Lock()
	kept := e.asks[:0]
	for _, x := range e.asks {
		if x.TaskID != a.TaskID || x.Kind != a.Kind {
			kept = append(kept, x)
		}
	}
	e.asks = append(kept, a)
	e.mu.Unlock()
	if e.OnAsk != nil {
		go e.OnAsk()
	}
	e.notify()
}

// rootOfPath se puede cambiar en las pruebas.
var rootOfPath = volumeRoot

// volumeRoot devuelve la raíz del disco donde está la ruta ("" si no se sabe).
func volumeRoot(p string) string {
	p = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(p), "?D?"), "?F?")
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if v := filepath.VolumeName(p); v != "" {
		if strings.HasPrefix(v, `\\`) {
			return v // recurso de red
		}
		return v + string(filepath.Separator)
	}
	for q := p; ; q = filepath.Dir(q) {
		if isDriveRoot(q) {
			if q == "/" {
				return "" // el disco del sistema nunca se "conecta"
			}
			return q
		}
		if filepath.Dir(q) == q {
			return ""
		}
	}
}

func taskDriveRoots(t Task) []string {
	seen := map[string]bool{}
	var out []string
	add := func(l Location) {
		if l.Kind != "" && l.Kind != "local" {
			return
		}
		if r := rootOfPath(l.Path); r != "" && !seen[strings.ToLower(r)] {
			seen[strings.ToLower(r)] = true
			out = append(out, r)
		}
	}
	for _, s := range t.Sources {
		add(s)
	}
	for _, d := range t.Destinations {
		add(d)
	}
	return out
}

func driveConnected(root string) bool {
	fi, err := os.Stat(root)
	return err == nil && fi.IsDir()
}

func (e *Engine) driveWatcher() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		e.checkDrives()
		e.checkWaiting()
		select {
		case <-tick.C:
		case <-e.quit:
			return
		}
	}
}

func (e *Engine) checkDrives() {
	first := e.drives == nil
	if first {
		e.drives = map[string]bool{}
	}
	now := map[string]bool{}
	var newly []string
	for _, t := range e.store.GetTasks() {
		if !t.Enabled || t.OnConnect == "" {
			continue
		}
		for _, r := range taskDriveRoots(t) {
			k := strings.ToLower(r)
			if _, done := now[k]; done {
				continue
			}
			c := driveConnected(r)
			now[k] = c
			if was, known := e.drives[k]; c && known && !was && !first {
				newly = append(newly, r)
			}
		}
	}
	e.drives = now
	for _, r := range newly {
		e.driveArrived(r)
	}
}

func (e *Engine) driveArrived(root string) {
	serial := volumeSerial(root)
	for _, t := range e.store.GetTasks() {
		if !t.Enabled || t.OnConnect == "" {
			continue
		}
		roots := taskDriveRoots(t)
		uses, ready := false, true
		for _, r := range roots {
			if strings.EqualFold(r, root) {
				uses = true
			}
			if !driveConnected(r) {
				ready = false
			}
		}
		if !uses {
			continue
		}
		st := e.store.State(t.ID)
		if serial != "" {
			k := strings.ToLower(root)
			if old := st.Volumes[k]; old != "" && old != serial {
				e.log.Warn("Se conectó un disco en %s, pero no es el de la tarea %q: no se copia nada", root, t.Name)
				continue
			}
			if st.Volumes[k] != serial {
				e.store.SetVolume(t.ID, k, serial)
			}
		}
		if !ready {
			e.log.Info("Se conectó %s (tarea %q), pero falta otro disco de la tarea", root, t.Name)
			continue
		}
		if t.OnConnectHours > 0 && !st.LastRun.IsZero() && time.Since(st.LastRun) < time.Duration(t.OnConnectHours)*time.Hour {
			e.log.Info("Se conectó %s: la tarea %q ya corrió hace menos de %d h", root, t.Name, t.OnConnectHours)
			continue
		}
		switch t.OnConnect {
		case "copiar":
			e.log.Info("Se conectó %s: se ejecuta la tarea %q", root, t.Name)
			e.Enqueue(t.ID, false, "", "al conectar el disco")
		case "comparar", "preguntar":
			e.log.Info("Se conectó %s: se pregunta por la tarea %q", root, t.Name)
			e.AddAsk(ConnectAsk{TaskID: t.ID, Task: t.Name, Kind: t.OnConnect, Drive: root})
		}
	}
	e.notify()
}

// ClearAsks quita las preguntas de una tarea de un tipo (ya contestadas por otro lado).
func (e *Engine) ClearAsks(taskID, kind string) {
	e.mu.Lock()
	kept := e.asks[:0]
	for _, a := range e.asks {
		if a.TaskID != taskID || a.Kind != kind {
			kept = append(kept, a)
		}
	}
	e.asks = kept
	e.mu.Unlock()
}

// AskDone quita una pregunta pendiente (la contestó la interfaz).
func (e *Engine) AskDone(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.asks[:0]
	for _, a := range e.asks {
		if a.ID != id {
			kept = append(kept, a)
		}
	}
	e.asks = kept
}

// missingDrives: discos (o la unidad de Google Drive para escritorio) de los
// orígenes y destinos locales de la tarea que no están conectados ahora.
func missingDrives(t Task) []string {
	var out []string
	for _, r := range taskDriveRoots(t) {
		if !driveConnected(r) {
			out = append(out, r)
		}
	}
	return out
}

// missingRoot devuelve el disco del destino si no está conectado ("" si está).
func missingRoot(l Location) string {
	if l.Kind != "" && l.Kind != "local" {
		return ""
	}
	if r := rootOfPath(l.Path); r != "" && !driveConnected(r) {
		return r
	}
	return ""
}

// canRunNow: hay al menos un origen y un destino disponibles. Si falta sólo
// uno de varios destinos, se copia a los que están (y al otro cuando aparezca).
func canRunNow(t Task) bool {
	some := func(ls []Location) bool {
		for _, l := range ls {
			if missingRoot(l) == "" {
				return true
			}
		}
		return len(ls) == 0
	}
	return some(t.Sources) && some(t.Destinations)
}

// Waiting: discos que espera la tarea (nil si no espera ninguno).
func (e *Engine) Waiting(taskID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.waiting[taskID]
}

// waitForDrives anota la tarea para hacerla apenas aparezcan sus discos.
func (e *Engine) waitForDrives(t Task, miss []string) {
	e.mu.Lock()
	if e.waiting == nil {
		e.waiting = map[string][]string{}
	}
	_, already := e.waiting[t.ID]
	e.waiting[t.ID] = miss
	e.mu.Unlock()
	if !already {
		e.log.Warn("La tarea %q espera a que aparezca %s (un disco desconectado o Google Drive que todavía no arrancó): se hace sola apenas esté", t.Name, strings.Join(miss, ", "))
	}
	e.notify()
}

// checkWaiting lanza las tareas que esperaban un disco que ya apareció.
func (e *Engine) checkWaiting() {
	e.mu.Lock()
	var ready []string
	for id, miss := range e.waiting {
		ok := true
		for _, r := range miss {
			if !driveConnected(r) {
				ok = false
				break
			}
		}
		if ok {
			ready = append(ready, id)
			delete(e.waiting, id)
		}
	}
	e.mu.Unlock()
	for _, id := range ready {
		if t, ok := e.store.GetTask(id); ok && t.Enabled {
			e.log.Info("Ya está %s: se hace la tarea %q", strings.Join(taskDriveRoots(t), ", "), t.Name)
			e.Enqueue(t.ID, false, "", "apareció el disco")
		}
	}
}

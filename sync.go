package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Sincronizar en los dos sentidos (pedido de Joaquín, 14/12/2026).
//
// Un origen local (A, por ejemplo E:\) y un destino local (B, por ejemplo la
// carpeta de Google Drive para escritorio). Después de cada sincronización se
// guarda una foto de los dos lados (TaskState.Sync) para saber de qué lado
// cambió cada archivo:
//   - lo nuevo o modificado en A se copia solo a B (el respaldo no se frena);
//   - lo nuevo o modificado en B NUNCA se copia solo a A: queda pendiente y se
//     pregunta (se abre la ventana);
//   - si cambió de los dos lados, o se borró de un lado, también se pregunta;
//   - nada se pierde: lo que se reemplaza o se borra queda en los puntos de
//     restauración (B/_Resguardo versiones/<fecha>/, con "Origen/" para lo de A).
// La primera vez (sin foto) no se copia nada solo: todo lo distinto se pregunta.

type SyncSide struct {
	Has  bool  `json:"h,omitempty"`
	Size int64 `json:"s,omitempty"`
	Mod  int64 `json:"m,omitempty"` // unix segundos
}

type SyncStamp struct {
	A SyncSide `json:"a"`
	B SyncSide `json:"b"`
}

// SyncItem es un cambio que espera una respuesta.
type SyncItem struct {
	Rel  string   `json:"rel"`
	Kind string   `json:"kind"` // subir | bajar | conflicto | borrado_destino | borrado_origen
	A    SyncSide `json:"a"`
	B    SyncSide `json:"b"`
}

const syncOriginDir = "Origen" // dentro del punto de restauración: lo que vino de A

func sideOf(e *Entry) SyncSide {
	if e == nil {
		return SyncSide{}
	}
	return SyncSide{Has: true, Size: e.Size, Mod: e.MTime.Unix()}
}

func sameSide(x, y SyncSide) bool {
	if x.Has != y.Has {
		return false
	}
	if !x.Has {
		return true
	}
	d := x.Mod - y.Mod
	if d < 0 {
		d = -d
	}
	return x.Size == y.Size && d <= 2
}

// syncSkip: cosas que nunca se sincronizan (de Resguardo, del sistema o del Drive).
func syncSkip(rel string) bool {
	first := rel
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		first = rel[:i]
	}
	if isReservedTop(first) {
		return true
	}
	base := strings.ToLower(filepath.Base(rel))
	switch base {
	case "desktop.ini", "thumbs.db", ".ds_store", "icon\r":
		return true
	}
	return strings.HasSuffix(base, ".rsgtmp") || strings.HasPrefix(base, "~$") || strings.HasPrefix(base, ".~lock.") || strings.HasSuffix(base, ".tmp.drivedownload") || strings.HasSuffix(base, ".tmp.driveupload")
}

// syncRoots devuelve las dos carpetas que se sincronizan, la raíz del destino
// (donde van los puntos de restauración) y la ruta de B dentro de esa raíz.
func syncRoots(rc *RunCtx) (a, b, root, inRoot string, err error) {
	t := rc.task
	if len(t.Sources) != 1 || len(t.Destinations) != 1 {
		return "", "", "", "", errors.New("para sincronizar en los dos sentidos la tarea tiene que tener un solo origen y un solo destino")
	}
	src, dst := t.Sources[0], t.Destinations[0]
	if (src.Kind != "" && src.Kind != "local") || (dst.Kind != "" && dst.Kind != "local") || src.ForceFile {
		return "", "", "", "", errors.New("para sincronizar en los dos sentidos el origen y el destino tienen que ser carpetas de esta computadora (la carpeta de Google Drive para escritorio sirve)")
	}
	if !(t.Compression == "" || t.Compression == "ninguna") || t.Encrypt {
		return "", "", "", "", errors.New("para sincronizar en los dos sentidos la tarea no puede comprimir ni cifrar")
	}
	a = filepath.Clean(expandTokens(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(src.Path), "?D?"), "?F?"), &t))
	base := expandTokens(strings.TrimSpace(dst.Path), &t)
	if base == "" {
		return "", "", "", "", errors.New("el destino no tiene ruta")
	}
	t.Direct, t.Separated = true, false
	rc.task = t
	_, root, _ = rc.destLayout(LocalFS{}, base, TypeFull, "")
	if isContentsOnly(t) {
		b = root
	} else {
		top := filepath.Base(a)
		if top == "." || top == string(filepath.Separator) || strings.HasSuffix(top, ":") {
			top = sanitizeName(strings.TrimSuffix(strings.ReplaceAll(a, ":", ""), string(filepath.Separator)))
		}
		inRoot = top
		b = filepath.Join(root, top)
	}
	return a, b, root, inRoot, nil
}

func scanSyncSide(ctx context.Context, dir string, filter *Filter, s Settings, log *Logger, unreadable *[]string) (map[string]*Entry, error) {
	out := map[string]*Entry{}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return out, err
	}
	ents, warns, err := ScanSources(ctx, []string{dir}, ScanOptions{Subdirs: true, ContentsOnly: true, FollowReparse: !s.IgnoreReparsePoints, Filter: filter, Unreadable: unreadable}, log)
	if err != nil {
		return nil, err
	}
	for _, w := range warns {
		log.Warn("%s", w)
	}
	for i := range ents {
		e := ents[i]
		if e.Dir || syncSkip(e.Rel) {
			continue
		}
		out[e.Rel] = &e
	}
	return out, nil
}

func runSync(rc *RunCtx, rec *BackupRecord, filter *Filter) (*BackupRecord, error) {
	task := rc.task
	a, b, root, inRoot, err := syncRoots(rc)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(a); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("no se encontró el origen %s: no se sincroniza nada", a)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		if len(rc.store.State(task.ID).Sync) > 0 {
			return nil, fmt.Errorf("no se encontró el destino %s, que ya estaba sincronizado: no se toca nada", root)
		}
		// La carpeta del destino tiene que existir (un disco o el Drive desconectado no se trata como "todo borrado").
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, fmt.Errorf("no se pudo usar el destino %s: %v", root, err)
		}
	}
	rc.log.Info("Sincronizar en los dos sentidos: %s ↔ %s", a, b)
	rc.prog.Set("Comparando los dos lados")
	var unreadable []string
	ea, err := scanSyncSide(rc.ctx, a, filter, rc.settings, rc.log, &unreadable)
	if err != nil {
		return nil, err
	}
	eb, err := scanSyncSide(rc.ctx, b, filter, rc.settings, rc.log, &unreadable)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	st := rc.store.State(task.ID)
	first := st.Sync == nil
	prev := st.Sync
	if prev == nil {
		prev = map[string]SyncStamp{}
	}
	// Un lado vacío de golpe no es "borré todo": es un disco que falló o un Drive
	// que todavía no cargó.
	if len(prev) >= 5 && (len(ea) == 0 || len(eb) == 0) {
		empty := a
		if len(eb) == 0 {
			empty = b
		}
		return nil, fmt.Errorf("%s aparece vacío y la última vez tenía archivos: no se toca nada. Si lo vaciaste a propósito, usá Más… → Reiniciar", empty)
	}
	if underAny("", unreadable) {
		return nil, errors.New("no se pudo leer uno de los dos lados: no se sincroniza nada")
	}
	eb, prev = matchCase(ea, eb), matchCase(ea, prev)
	rels := map[string]bool{}
	for r := range ea {
		rels[r] = true
	}
	for r := range eb {
		rels[r] = true
	}
	for r := range prev {
		rels[r] = true
	}
	keys := make([]string, 0, len(rels))
	for r := range rels {
		keys = append(keys, r)
	}
	sort.Strings(keys)

	next := map[string]SyncStamp{}
	var pending []SyncItem
	var uploads, autoDeletes []string
	for _, r := range keys {
		sa, sb := sideOf(ea[r]), sideOf(eb[r])
		p, known := prev[r]
		if underAny(r, unreadable) {
			if known {
				next[r] = p // no se pudo leer: ni se copia ni se da por borrado
			}
			continue
		}
		kind := ""
		switch {
		case !sa.Has && !sb.Has:
			continue // ya no está en ningún lado
		case sameSide(sa, sb):
			next[r] = SyncStamp{A: sa, B: sb}
			continue
		}
		chA := !known || !sameSide(sa, p.A)
		chB := !known || !sameSide(sb, p.B)
		// Mismo contenido de los dos lados (por ejemplo, Google Drive le cambió la
		// fecha al archivo después de subirlo): ya está sincronizado.
		if sa.Has && sb.Has && sa.Size == sb.Size && sameContent(ea[r].Abs, eb[r].Abs) {
			next[r] = SyncStamp{A: sa, B: sb}
			continue
		}
		// El destino quedó con una versión VIEJA (más vieja que la del origen y no
		// tocada después de la última sincronización): no es trabajo hecho en el
		// destino, así que se vuelve a subir la del origen sin preguntar.
		if known && chB && sa.Has && sb.Has && staleDest(sa, sb, p) {
			uploads = append(uploads, r)
			continue
		}
		// Archivos que el DAW crea y borra solo (auto-guardados, copias .bak): si se
		// borraron del origen y en el destino no se tocaron, se quitan del destino
		// sin preguntar (quedan en los puntos de restauración).
		if known && chA && !chB && !sa.Has && sb.Has && dawAutoFile(r) {
			autoDeletes = append(autoDeletes, r)
			continue
		}
		switch {
		case first:
			switch {
			case sa.Has && !sb.Has:
				kind = "subir"
			case !sa.Has && sb.Has:
				kind = "bajar"
			default:
				kind = "conflicto"
			}
		case !known: // archivo que no estaba en la foto
			switch {
			case sa.Has && !sb.Has:
				uploads = append(uploads, r) // nuevo en el origen: se sube solo
				continue
			case !sa.Has && sb.Has:
				kind = "bajar"
			default:
				kind = "conflicto"
			}
		case !chA && !chB:
			// Ya preguntado y contestado "dejar como está": no se vuelve a preguntar.
			next[r] = p
			continue
		case chA && !chB:
			if sa.Has {
				uploads = append(uploads, r) // nuevo o modificado en el origen: se sube solo
				continue
			}
			kind = "borrado_origen"
		case !chA && chB:
			if sb.Has {
				kind = "bajar"
			} else {
				kind = "borrado_destino"
			}
		default: // cambió de los dos lados
			switch {
			case sa.Has && sb.Has:
				kind = "conflicto"
			case sa.Has:
				kind = "borrado_destino"
			default:
				kind = "borrado_origen"
			}
		}
		pending = append(pending, SyncItem{Rel: r, Kind: kind, A: sa, B: sb})
		if known {
			next[r] = p // se mantiene la foto anterior hasta que se conteste
		}
	}

	// Freno ante cambios raros: no se toca nada y se pregunta.
	replaced := 0
	for _, r := range uploads {
		if eb[r] != nil {
			replaced++
		}
	}
	if !rc.approved && suspicious(rc.settings, replaced+len(autoDeletes), len(eb)) {
		al := TaskAlert{Kind: "frenada", Dest: b, Changed: replaced, Removed: len(autoDeletes), Total: len(eb), Text: guardText(replaced, len(autoDeletes), len(eb))}
		for _, r := range uploads {
			if eb[r] != nil {
				al.Items = append(al.Items, PreviewItem{Rel: r, Size: ea[r].Size, Kind: "modificado"})
			}
		}
		for _, r := range autoDeletes {
			al.Items = append(al.Items, PreviewItem{Rel: r, Size: eb[r].Size, Kind: "quitar"})
		}
		rc.alerts = append(rc.alerts, al)
		return nil, fmt.Errorf("se frenó antes de tocar nada: %s. Revisalo y confirmá en la tarea", al.Text)
	}
	need := make([]planItem, 0, len(uploads))
	for _, r := range uploads {
		need = append(need, planItem{Rel: r, Size: ea[r].Size, MTime: ea[r].MTime})
	}
	skip := rc.checkSpace(LocalFS{}, b, b, need, true)

	// Subir lo del origen.
	rc.restoreTS = snapName(rec.Started)
	var total int64
	for _, r := range uploads {
		total += ea[r].Size
	}
	rc.prog.SetTotals(len(uploads), total)
	for _, r := range uploads {
		keepPrev := func() {
			if p, ok := prev[r]; ok {
				next[r] = p
			}
		}
		if rc.ctx.Err() != nil {
			keepPrev() // cancelado: lo que faltaba se sube la próxima vez
			continue
		}
		if skip[r] {
			rc.prog.FileDone()
			keepPrev() // no entró: se sube cuando haya lugar
			continue
		}
		e := ea[r]
		target := filepath.Join(b, filepath.FromSlash(r))
		rc.prog.SetCurrent(r)
		if !sameSide(statSide(target), sideOf(eb[r])) {
			rc.log.Warn("%s cambió en el destino mientras se sincronizaba: se revisa la próxima vez", r)
			keepPrev()
			continue
		}
		undo, err := rc.keepRestorePoint(LocalFS{}, root, rc.restoreTS, joinRel(inRoot, r), target)
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(e.Abs)
		}
		if err == nil {
			err = rc.copier.CopyFile(LocalFS{}, e.Abs, target, info, false)
		}
		if errors.Is(err, errChangedDuringCopy) {
			rc.log.Warn("%s cambió durante la copia; se vuelve a copiar la próxima vez", e.Real)
			err = nil
		}
		if err != nil {
			undo()
			if !errors.Is(err, context.Canceled) {
				rc.fail("%s: %v", e.Real, err)
			}
			keepPrev()
			continue
		}
		rc.log.Detail("Subido %s", r)
		rc.files++
		rc.bytes += e.Size
		rc.prog.FileDone()
		nb := SyncSide{Has: true, Size: e.Size, Mod: e.MTime.Unix()}
		if fi, err := os.Stat(target); err == nil {
			nb = SyncSide{Has: true, Size: fi.Size(), Mod: fi.ModTime().Unix()}
		}
		next[r] = SyncStamp{A: sideOf(e), B: nb}
	}
	for _, r := range autoDeletes {
		if rc.ctx.Err() != nil {
			next[r] = prev[r]
			continue
		}
		if _, err := rc.keepRestorePoint(LocalFS{}, root, rc.restoreTS, joinRel(inRoot, r), filepath.Join(b, filepath.FromSlash(r))); err != nil {
			rc.log.Warn("%s: %v", r, err)
			next[r] = prev[r]
			continue
		}
		rc.log.Detail("Quitado del destino (el DAW lo borró del origen): %s", r)
	}
	rc.pruneRestorePoints(LocalFS{}, root)

	st.Sync = next
	st.SyncPending = pending
	st.LastRun = time.Now()
	sig := syncSignature(pending)
	askNow := len(pending) > 0 && sig != st.SyncAsked
	if askNow {
		st.SyncAsked = sig
	}
	if len(pending) == 0 {
		st.SyncAsked = ""
	}
	_ = rc.store.SaveState(task.ID)

	if len(pending) == 0 && rc.engine != nil {
		rc.engine.ClearAsks(task.ID, "sincronizar")
	}
	if len(pending) > 0 {
		rc.log.Warn("%d %s %s esperando tu respuesta (Tareas → %s → Revisar)", len(pending), plural(len(pending), "cambio", "cambios"), map[bool]string{true: "están", false: "está"}[len(pending) != 1], task.Name)
		if askNow && rc.engine != nil {
			rc.engine.AddAsk(ConnectAsk{TaskID: task.ID, Task: task.Name, Kind: "sincronizar", Drive: b, Count: len(pending)})
		}
	}
	rec.Finished = time.Now()
	rec.Files, rec.Bytes, rec.Errors = rc.files, rc.bytes, rc.errors
	rec.Outputs = []Output{{Dest: 0, Path: b, Kind: "sincronizado"}}
	switch {
	case rc.ctx.Err() != nil:
		rec.Status = "cancelado"
	case rc.errors > 0:
		rec.Status = "errores"
	default:
		rec.Status = "ok"
	}
	_ = rc.store.AddRecord(*rec)
	return rec, nil
}

func joinRel(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func syncSignature(items []SyncItem) string {
	h := sha1.New()
	for _, it := range items {
		fmt.Fprintf(h, "%s|%s|%d|%d|%d|%d\n", it.Rel, it.Kind, it.A.Size, it.A.Mod, it.B.Size, it.B.Mod)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SyncAction es lo que el usuario eligió para un cambio pendiente.
type SyncAction struct {
	Rel    string `json:"rel"`
	Action string `json:"action"` // origen (dejar el del origen) | destino (dejar el del destino) | ambos | dejar
}

// applySync aplica las respuestas. Corre como trabajo de la cola.
func applySync(ctx context.Context, prog *Progress, store *Store, task Task, settings Settings, log *Logger, actions []SyncAction) error {
	rc := &RunCtx{ctx: ctx, store: store, log: log, prog: prog, task: task, settings: settings}
	rc.copier = &Copier{ctx: ctx, prog: prog, settings: settings, log: log}
	a, b, root, inRoot, err := syncRoots(rc)
	if err != nil {
		return err
	}
	st := store.State(task.ID)
	byRel := map[string]SyncItem{}
	for _, it := range st.SyncPending {
		byRel[it.Rel] = it
	}
	if st.Sync == nil {
		st.Sync = map[string]SyncStamp{}
	}
	rc.restoreTS = snapName(time.Now())
	prog.SetTotals(len(actions), 0)
	done := map[string]bool{}
	stat := statSide
	copyOver := func(from, to string, keep func() (func(), error)) error {
		info, err := os.Stat(from)
		if err != nil {
			return err
		}
		undo, err := keep()
		if err != nil {
			return err
		}
		if err = rc.copier.CopyFile(LocalFS{}, from, to, info, false); err != nil {
			undo()
		}
		return err
	}
	noKeep := func() (func(), error) { return func() {}, nil }
	errs := 0
	for _, ac := range actions {
		if ctx.Err() != nil {
			break
		}
		it, ok := byRel[ac.Rel]
		if !ok {
			continue
		}
		pa := filepath.Join(a, filepath.FromSlash(it.Rel))
		pb := filepath.Join(b, filepath.FromSlash(it.Rel))
		// Seguridad: que el cambio siga siendo el mismo que se mostró.
		if !sameSide(stat(pa), it.A) || !sameSide(stat(pb), it.B) {
			log.Warn("%s cambió mientras se revisaba: se vuelve a preguntar en la próxima sincronización", it.Rel)
			continue
		}
		prog.SetCurrent(it.Rel)
		keepA := func() (func(), error) { return func() {}, keepOriginPoint(rc, root, pa, it.Rel) }
		keepB := func() (func(), error) {
			return rc.keepRestorePoint(LocalFS{}, root, rc.restoreTS, joinRel(inRoot, it.Rel), pb)
		}
		var err error
		switch ac.Action {
		case "origen": // queda lo del origen en los dos lados
			if it.A.Has {
				err = copyOver(pa, pb, keepB)
			} else {
				_, err = keepB() // se borró en el origen: se borra del destino (queda en los puntos de restauración)
			}
		case "destino": // queda lo del destino en los dos lados
			if it.B.Has {
				err = copyOver(pb, pa, keepA)
			} else {
				if _, err = keepA(); err == nil {
					if err = os.Remove(pa); os.IsNotExist(err) {
						err = nil
					}
				}
			}
		case "ambos": // conflicto: la versión del destino queda con otro nombre en los dos lados
			if it.A.Has && it.B.Has {
				alt := altName(it.Rel, time.Unix(it.B.Mod, 0))
				for n := 2; n < 100 && (stat(filepath.Join(a, filepath.FromSlash(alt))).Has || stat(filepath.Join(b, filepath.FromSlash(alt))).Has); n++ {
					ext := filepath.Ext(alt) // ya hay uno con ese nombre: no se pisa
					alt = strings.TrimSuffix(strings.TrimSuffix(alt, ext), fmt.Sprintf(" %d", n-1)) + fmt.Sprintf(" %d", n) + ext
				}
				pa2 := filepath.Join(a, filepath.FromSlash(alt))
				pb2 := filepath.Join(b, filepath.FromSlash(alt))
				if err = copyOver(pb, pa2, noKeep); err == nil {
					if err = os.Rename(pb, pb2); err == nil {
						err = copyOver(pa, pb, noKeep)
					}
				}
				if err == nil {
					st.Sync[alt] = SyncStamp{A: stat(pa2), B: stat(pb2)}
				}
			} else {
				err = fmt.Errorf("no hay dos versiones")
			}
		case "dejar": // no tocar nada y no volver a preguntar por este cambio
		default:
			continue
		}
		if err != nil {
			errs++
			log.Error("%s: %v", it.Rel, err)
			continue
		}
		na, nb := stat(pa), stat(pb)
		if !na.Has && !nb.Has {
			delete(st.Sync, it.Rel)
		} else {
			st.Sync[it.Rel] = SyncStamp{A: na, B: nb}
		}
		done[it.Rel] = true
		prog.FileDone()
		log.Detail("Sincronizado %s (%s)", it.Rel, ac.Action)
	}
	var left []SyncItem
	for _, it := range st.SyncPending {
		if !done[it.Rel] {
			left = append(left, it)
		}
	}
	st.SyncPending = left
	st.SyncAsked = syncSignature(left)
	if len(left) == 0 {
		st.SyncAsked = ""
	}
	rc.pruneRestorePoints(LocalFS{}, root)
	_ = store.SaveState(task.ID)
	log.Info("Sincronización revisada: %d %s aplicados, %d pendientes", len(done), plural(len(done), "cambio", "cambios"), len(left))
	if errs > 0 {
		return fmt.Errorf("%d cambios no se pudieron aplicar (ver el registro)", errs)
	}
	return nil
}

// keepOriginPoint copia un archivo del origen a los puntos de restauración del
// destino (en "<fecha>/Origen/…") antes de reemplazarlo o borrarlo.
func keepOriginPoint(rc *RunCtx, root, path, rel string) error {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	dst := filepath.Join(root, restorePointsDir, rc.restoreTS, syncOriginDir, filepath.FromSlash(rel))
	if err := rc.copier.CopyFile(LocalFS{}, path, dst, info, false); err != nil {
		return fmt.Errorf("no se tocó, porque no se pudo guardar su versión anterior: %w", err)
	}
	return nil
}

func statSide(p string) SyncSide {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return SyncSide{}
	}
	return SyncSide{Has: true, Size: fi.Size(), Mod: fi.ModTime().Unix()}
}

// matchCase: en Windows y Mac, si sólo cambiaron las mayúsculas del nombre, es
// el mismo archivo: se usa el nombre que tiene en el origen.
func matchCase[V any](ea map[string]*Entry, m map[string]V) map[string]V {
	if !foldRel || m == nil {
		return m
	}
	names := make(map[string]string, len(ea))
	for r := range ea {
		names[relKey(r)] = r
	}
	out := make(map[string]V, len(m))
	for r, v := range m {
		if n, ok := names[relKey(r)]; ok {
			r = n
		}
		out[r] = v
	}
	return out
}

// altName: "Audio/tema.cpr" → "Audio/tema (destino 14-12 10.30).cpr"
func altName(rel string, t time.Time) string {
	dir, file := filepath.Split(filepath.FromSlash(rel))
	ext := filepath.Ext(file)
	name := strings.TrimSuffix(file, ext) + " (destino " + t.Format("02-01 15.04") + ")" + ext
	return filepath.ToSlash(filepath.Join(dir, name))
}

// syncIsFirst: "subir" sólo aparece en la primera sincronización.
func syncIsFirst(items []SyncItem) bool {
	for _, it := range items {
		if it.Kind == "subir" {
			return true
		}
	}
	return false
}

// staleDest: el archivo del destino cambió desde la última sincronización pero
// es más viejo que el del origen y no es posterior a esa sincronización (un
// programa de la nube que volvió a una versión anterior, por ejemplo).
func staleDest(sa, sb SyncSide, p SyncStamp) bool {
	last := p.A.Mod
	if p.B.Mod > last {
		last = p.B.Mod
	}
	return sb.Mod < sa.Mod-2 && sb.Mod <= last+2
}

// sameContent compara dos archivos chicos byte a byte (los grandes no, para no
// bajar de la nube archivos que no están en la computadora).
func sameContent(a, b string) bool {
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	ia, err := fa.Stat()
	if err != nil || ia.Size() > 64<<20 {
		return false
	}
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	ba, bb := make([]byte, 256<<10), make([]byte, 256<<10)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			return false
		}
		if ea != nil || eb != nil {
			return (ea == io.EOF || ea == io.ErrUnexpectedEOF) && (eb == io.EOF || eb == io.ErrUnexpectedEOF)
		}
	}
}

// dawAutoFile: auto-guardados y copias de seguridad que los DAW crean y rotan solos.
func dawAutoFile(rel string) bool {
	l := strings.ToLower(rel)
	base := filepath.Base(l)
	switch {
	case strings.HasSuffix(base, ".bak"), strings.HasSuffix(base, ".csh"), strings.HasSuffix(base, ".peak"), strings.HasSuffix(base, ".asd"):
		return true
	case strings.Contains(l, "/auto saves/"), strings.HasPrefix(l, "auto saves/"): // Cubase
		return true
	case strings.Contains(l, "/backup/") && strings.HasSuffix(base, ".als"): // Ableton
		return true
	case strings.Contains(l, "session file backups/"): // Pro Tools
		return true
	}
	return false
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RunCtx agrupa todo lo que necesita una ejecución de tarea.
type RunCtx struct {
	ctx      context.Context
	store    *Store
	log      *Logger
	prog     *Progress
	copier   *Copier
	task     Task
	settings Settings
	reason   string
	force    bool
	project  string // tareas de proyectos: sólo este proyecto ("" = todos)
	errors   int
	files    int
	bytes    int64

	restoreTS string // carpeta del punto de restauración de esta corrida
	// Para el espejo: qué excluyen los filtros y de dónde viene cada cosa del destino.
	filter     *Filter
	unreadable []string          // lo que no se pudo leer del origen: el espejo no lo toca
	srcRoot    string            // "sólo lo de adentro": la carpeta del origen
	topReal    map[string]string // si no: carpeta de primer nivel → ruta en el origen
	engine     *Engine
	approved   bool        // alguien vio la vista previa y confirmó
	alerts     []TaskAlert // avisos para dejar en la tarea
}

func (rc *RunCtx) fail(format string, a ...any) {
	rc.errors++
	rc.log.Error(format, a...)
}

func typeLabel(t string) string {
	switch t {
	case TypeFull:
		return "Completo"
	case TypeIncr:
		return "Incremental"
	case TypeDiff:
		return "Diferencial"
	case TypeDummy:
		return "Ficticio"
	case TypeProjects:
		return "Proyectos"
	}
	return t
}

func stampOf(e Entry) FileStamp { return FileStamp{Size: e.Size, MTime: e.MTime.UnixNano()} }

func lastFullRecord(h []BackupRecord) *BackupRecord {
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Type == TypeFull && (h[i].Status == "ok" || h[i].Status == "errores") {
			return &h[i]
		}
	}
	return nil
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// effectiveType decide si esta corrida es completa, incremental o diferencial.
func (rc *RunCtx) effectiveType(st *TaskState, h []BackupRecord) (string, string) {
	t := rc.task.Type
	if t != TypeIncr && t != TypeDiff {
		return t, ""
	}
	now := time.Now()
	switch {
	case rc.force:
		return TypeFull, "se forzó un respaldo completo"
	case lastFullRecord(h) == nil && (rc.settings.FirstBackupFull || len(st.Full) == 0):
		return TypeFull, "es el primer respaldo de la tarea"
	case rc.task.FullEvery > 0 && st.SinceFull >= rc.task.FullEvery-1:
		return TypeFull, fmt.Sprintf("toca el completo (uno cada %d)", rc.task.FullEvery)
	case rc.task.FixedFullWeekday >= 0 && int(now.Weekday()) == rc.task.FixedFullWeekday && !sameDay(st.LastFull, now):
		return TypeFull, "es el día fijo del respaldo completo"
	}
	return t, ""
}

// runClassic ejecuta una tarea de copia de carpetas (y los tipos viejos completo / incremental / diferencial).
func runClassic(rc *RunCtx) (*BackupRecord, error) {
	task := rc.task
	st := rc.store.State(task.ID)
	hist := rc.store.History(task.ID)
	typ, why := rc.effectiveType(st, hist)
	start := time.Now()
	rec := &BackupRecord{ID: newID(), TaskID: task.ID, Type: typ, Started: start, Reason: rc.reason,
		Compression: task.Compression, Format: task.Format, Encrypted: task.Encrypt && task.Password != ""}
	if task.TwoWay {
		// (runSync cuenta lo suyo)
	} else if why != "" {
		rc.log.Info("Respaldo %s (%s)", strings.ToLower(typeLabel(typ)), why)
	} else {
		rc.log.Info("Respaldo %s", strings.ToLower(typeLabel(typ)))
	}

	if task.Encrypt && task.Password == "" && typ != TypeDummy {
		// Sin esto se haría una copia sin cifrar sin avisar (pasa con tareas importadas).
		return nil, fmt.Errorf("la tarea tiene el cifrado activado pero no tiene contraseña: ponela en la tarea (Compresión y cifrado) o desactivá el cifrado")
	}

	filter, err := NewFilter(&task)
	if err != nil {
		return nil, err
	}
	if task.TwoWay {
		return runSync(rc, rec, filter)
	}

	// Orígenes: los remotos se bajan primero a una carpeta temporal.
	tmpRoot := tempDir(rc.settings)
	var cleanup []string
	defer func() {
		for _, d := range cleanup {
			_ = os.RemoveAll(d)
		}
	}()
	var srcPaths []string
	for _, s := range task.Sources {
		if s.Kind == "ftp" || s.Kind == "sftp" {
			rc.prog.Set("Bajando origen remoto " + describeLocation(s))
			local, err := downloadRemote(rc, s, tmpRoot, filter)
			if err != nil {
				rc.fail("No se pudo bajar el origen %s: %v", describeLocation(s), err)
				continue
			}
			cleanup = append(cleanup, filepath.Dir(local))
			srcPaths = append(srcPaths, local)
			continue
		}
		p := strings.TrimSpace(s.Path)
		p = strings.TrimPrefix(strings.TrimPrefix(p, "?D?"), "?F?")
		srcPaths = append(srcPaths, expandTokens(p, &task))
	}

	// Instantáneas de volumen (VSS) para copiar archivos abiertos.
	var readRoot func(string) string
	if task.UseVSS && isWindows() {
		rc.prog.Set("Creando instantánea de volumen (VSS)")
		vs, err := newVSSSession(rc.ctx, srcPaths, rc.log)
		if err != nil {
			if rc.settings.CancelIfVSSFails {
				return nil, fmt.Errorf("no se pudo crear la instantánea de volumen: %w", err)
			}
			rc.log.Warn("No se pudo usar la instantánea de volumen (%v). Se copia sin VSS; ¿el programa se ejecuta como administrador?", err)
		} else {
			defer vs.Close()
			readRoot = vs.Map
		}
	}

	rc.prog.Set("Buscando archivos")
	entries, warns, err := ScanSources(rc.ctx, srcPaths, ScanOptions{
		Subdirs: task.IncludeSubdirs, IgnoreEmptyDirs: task.IgnoreEmptyDirs && !(typ == TypeFull && rc.settings.NeverIgnoreEmptyFull),
		AbsolutePaths: task.AbsolutePaths, ContentsOnly: isContentsOnly(task), FollowReparse: !rc.settings.IgnoreReparsePoints, Filter: filter, ReadRoot: readRoot, Unreadable: &rc.unreadable,
		OnProgress: func(n int, b int64) { rc.prog.Set(fmt.Sprintf("Buscando archivos (%d)", n)) },
	}, rc.log)
	if err != nil {
		return nil, err
	}
	for _, w := range warns {
		rc.fail("%s", w)
	}

	rc.filter = filter
	rc.topReal = map[string]string{}
	if isContentsOnly(task) && len(srcPaths) == 1 {
		rc.srcRoot = srcPaths[0]
	}
	for _, e := range entries {
		if !strings.Contains(e.Rel, "/") {
			rc.topReal[e.Rel] = e.Real
		}
	}
	useAttr := task.UseArchiveAttr && isWindows()
	var selected []Entry
	allFiles := map[string]Entry{}
	tops := map[string]bool{}
	dirs := map[string]bool{}
	for _, e := range entries {
		if !strings.Contains(e.Rel, "/") {
			tops[e.Rel] = e.Dir
		}
		if e.Dir {
			dirs[e.Rel] = true
		}
		if e.Dir {
			if typ == TypeFull {
				selected = append(selected, e)
			}
			continue
		}
		allFiles[e.Rel] = e
		changed := true
		switch typ {
		case TypeIncr:
			if useAttr {
				changed = hasArchiveAttr(e.Real)
			} else {
				changed = st.Last[e.Real] != stampOf(e)
			}
		case TypeDiff:
			if useAttr {
				changed = hasArchiveAttr(e.Real)
			} else {
				changed = st.Full[e.Real] != stampOf(e)
			}
		}
		if changed {
			selected = append(selected, e)
		}
	}
	var nfiles int
	var nbytes int64
	for _, e := range selected {
		if !e.Dir {
			nfiles++
			nbytes += e.Size
		}
	}
	rc.log.Info("%d archivos para respaldar (%s)", nfiles, humanBytes(nbytes))
	if nfiles == 0 && typ != TypeFull && !rc.settings.SaveEmptyBackups {
		rc.log.Info("No hay cambios desde el último respaldo: no se crea un respaldo vacío")
		if task.Mirror && !task.Separated && (task.Compression == "" || task.Compression == "ninguna") {
			// Puede que sólo se hayan borrado archivos: el espejo igual tiene que limpiar.
			for di, dest := range task.Destinations {
				if rc.ctx.Err() != nil {
					break
				}
				if err := rc.mirrorOnly(di, dest, allFiles, dirs, tops); err != nil {
					rc.fail("Destino %s: %v", describeLocation(dest), err)
				}
			}
		}
		st.LastRun = time.Now()
		_ = rc.store.SaveState(task.ID)
		return nil, nil
	}
	rc.prog.SetTotals(nfiles*max(1, len(task.Destinations)), nbytes*int64(max(1, len(task.Destinations))))

	failed := map[string]bool{}
	tsName := formatTS(start, rc.settings.TimestampFormat)
	rc.restoreTS = snapName(start) // ordenable: el orden alfabético es el cronológico
	for di, dest := range task.Destinations {
		if rc.ctx.Err() != nil {
			break
		}
		if miss := missingRoot(dest); miss != "" {
			rc.fail("El destino %s no está conectado: se copia ahí apenas aparezca", miss)
			for _, e := range selected {
				failed[e.Rel] = true
			}
			continue
		}
		out, err := rc.toDestination(di, dest, typ, tsName, selected, allFiles, dirs, tops, failed)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				break
			}
			rc.fail("Destino %s: %v", describeLocation(dest), err)
			for _, e := range selected {
				failed[e.Rel] = true
			}
			continue
		}
		rec.Outputs = append(rec.Outputs, out...)
	}

	// Actualizar el estado sólo con lo que se copió bien a todos los destinos.
	if rc.ctx.Err() == nil || len(rec.Outputs) > 0 {
		for _, e := range selected {
			if e.Dir || failed[e.Rel] {
				continue
			}
			rc.files++
			rc.bytes += e.Size
			s := stampOf(e)
			st.Last[e.Real] = s
			if typ == TypeFull {
				st.Full[e.Real] = s
			}
			if useAttr && task.ClearArchiveAttr && typ != TypeDiff {
				clearArchiveAttr(e.Real)
			}
		}
		if typ == TypeFull && rc.ctx.Err() == nil {
			// en un completo, el estado completo es exactamente lo que hay ahora
			nf := map[string]FileStamp{}
			for _, e := range allFiles {
				if !failed[e.Rel] {
					nf[e.Real] = stampOf(e)
				}
			}
			st.Full = nf
			st.Last = copyStamps(nf)
		}
	}
	now := time.Now()
	st.LastRun = now
	if typ == TypeFull && rc.ctx.Err() == nil {
		st.LastFull = now
		st.SinceFull = 0
	} else if typ != TypeFull {
		st.SinceFull++
	}
	_ = rc.store.SaveState(task.ID)

	rec.Finished = time.Now()
	rec.Files, rec.Bytes, rec.Errors = rc.files, rc.bytes, rc.errors
	switch {
	case rc.ctx.Err() != nil:
		rec.Status = "cancelado"
	case rc.errors > 0:
		rec.Status = "errores"
	default:
		rec.Status = "ok"
	}
	if typ != TypeFull {
		if lf := lastFullRecord(hist); lf != nil {
			rec.Parent = lf.ID
		}
	}
	if len(hist) == 0 && rc.settings.ParkFirstBackup {
		rec.Parked = true
	}
	if len(rec.Outputs) > 0 {
		_ = rc.store.AddRecord(*rec)
	}
	if task.Separated && rc.ctx.Err() == nil {
		rc.applyRetention()
	}
	return rec, nil
}

func sizeOf(entries []Entry) (n int64) {
	for _, e := range entries {
		if !e.Dir {
			n += e.Size
		}
	}
	return n
}

func copyStamps(m map[string]FileStamp) map[string]FileStamp {
	o := make(map[string]FileStamp, len(m))
	for k, v := range m {
		o[k] = v
	}
	return o
}

// toDestination escribe la selección en un destino según el modo de compresión.
// isPlainCopy dice si la tarea copia carpetas (sin comprimir o un archivo
// comprimido por archivo), que es cuando tienen sentido el espejo y el modo directo.
func isPlainCopy(t Task) bool {
	return t.Compression == "" || t.Compression == "ninguna" || t.Compression == "individual"
}

// isDirect: cada carpeta de origen va tal cual dentro del destino, sin la
// carpeta con el nombre de la tarea ni la fecha.
func isDirect(t Task) bool {
	return t.Direct && !t.Separated && isPlainCopy(t)
}

// destLayout devuelve la carpeta donde se crea el respaldo (parent) y la
// carpeta dentro de la cual quedan los orígenes (root).
func (rc *RunCtx) destLayout(fsys FS, base, typ, tsName string) (parent, root, name string) {
	task := rc.task
	name = sanitizeName(task.Name)
	if task.Separated {
		name += " " + tsName
		if task.TypeInName {
			name += " (" + typeLabel(typ) + ")"
		}
	}
	parent = base
	if task.TopParentDir {
		parent = fsys.Join(base, sanitizeName(task.Name))
	}
	root = fsys.Join(parent, name)
	if isDirect(task) {
		root = parent
	}
	return parent, root, name
}

// safeTopName: nombre de una carpeta o archivo de primer nivel, sin rutas.
func safeTopName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\")
}

// onlyMatch dice si una entrada del primer nivel del destino pertenece a la tarea.
func onlyMatch(only []string, name string) bool {
	for _, top := range only {
		if !safeTopName(top) {
			continue
		}
		for _, suf := range []string{"", ".rsg", ".zip", ".7z"} {
			if strings.EqualFold(name, top+suf) {
				return true
			}
		}
	}
	return false
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// isContentsOnly: modo directo con un solo origen que se copia sin su carpeta.
func isContentsOnly(t Task) bool {
	if !isDirect(t) || len(t.Sources) != 1 || t.AbsolutePaths || t.Sources[0].ForceFile {
		return false
	}
	// Un disco entero (E:\) no tiene carpeta propia: siempre se copia lo de
	// adentro, sin crear una carpeta "E" en el destino.
	return t.ContentsOnly || sourceIsDriveRoot(t.Sources[0])
}

func sourceIsDriveRoot(s Location) bool {
	if s.Kind != "" && s.Kind != "local" {
		return false
	}
	p := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s.Path), "?D?"), "?F?")
	return p != "" && isDriveRoot(p)
}

// managedTops: lo que Resguardo copió antes en el primer nivel de este
// destino (según el historial). En el modo "sólo el contenido" el espejo
// puede quitar esas carpetas cuando desaparecen del origen; lo demás que haya
// en el destino (copias de otro programa, cosas tuyas) no se toca.
func (rc *RunCtx) managedTops(di int) map[string]bool {
	out := map[string]bool{}
	if rc.store == nil || !isContentsOnly(rc.task) {
		return out
	}
	for _, r := range rc.store.History(rc.task.ID) {
		for _, o := range r.Outputs {
			if o.Dest == di {
				for _, t := range o.Only {
					out[strings.ToLower(t)] = true
				}
			}
		}
	}
	return out
}

// sourceReadable: el origen único se puede leer y tiene algo adentro (si no,
// el espejo no quita nada del primer nivel: puede ser un disco desconectado).
func (rc *RunCtx) sourceReadable() bool {
	if !isContentsOnly(rc.task) || rc.task.Sources[0].Kind != "" && rc.task.Sources[0].Kind != "local" {
		return false
	}
	ents, err := os.ReadDir(expandTokens(rc.task.Sources[0].Path, &rc.task))
	return err == nil && len(ents) > 0
}

func sortedTops(tops map[string]bool) []string {
	out := make([]string, 0, len(tops))
	for t := range tops {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// mirrorOnly corre sólo la limpieza del espejo (cuando no hubo nada para copiar).
func (rc *RunCtx) mirrorOnly(di int, dest Location, all map[string]Entry, dirs, tops map[string]bool) error {
	fsys, base, err := openFS(dest, rc.settings)
	if err != nil {
		return err
	}
	defer fsys.Close()
	base = expandTokens(base, &rc.task)
	if base == "" {
		return fmt.Errorf("el destino no tiene ruta")
	}
	_, root, _ := rc.destLayout(fsys, base, rc.task.Type, "")
	if _, err := fsys.Stat(root); err != nil {
		return nil // todavía no hay copia
	}
	if fsys.Kind() == "local" {
		plan, err := rc.planDest(fsys, root, di, nil, all, tops, nil)
		if err != nil {
			return err
		}
		plan.Same = len(all)
		if err := rc.checkGuard(plan, describeLocation(dest)); err != nil {
			return err
		}
	}
	rc.mirrorClean(fsys, root, all, dirs, tops, di)
	return nil
}

func (rc *RunCtx) toDestination(di int, dest Location, typ, tsName string, selected []Entry, all map[string]Entry, dirs, tops map[string]bool, failed map[string]bool) ([]Output, error) {
	task := rc.task
	fsys, base, err := openFS(dest, rc.settings)
	if err != nil {
		return nil, err
	}
	defer fsys.Close()
	base = expandTokens(base, &task)
	if base == "" {
		return nil, fmt.Errorf("el destino no tiene ruta")
	}
	rc.log.Info("Destino: %s", describeLocation(Location{Kind: dest.Kind, Host: dest.Host, User: dest.User, Path: base}))
	parent, root, name := rc.destLayout(fsys, base, typ, tsName)
	direct := isDirect(task)
	var only []string
	if direct {
		only = sortedTops(tops)
	}
	if err := fsys.MkdirAll(parent); err != nil {
		return nil, fmt.Errorf("no se pudo crear la carpeta de destino: %w", err)
	}
	ext := ".zip"
	if task.Format == "7z" {
		ext = ".7z"
	}
	spec := ArchiveSpec{Format: task.Format, Level: task.Level, Comment: task.Comment,
		Encryption: rc.settings.ZipEncryption, StoredExt: parseStoredExt(rc.settings.StoredExtensions),
		SplitBytes: int64(task.SplitMB) * 1024 * 1024, AbsPaths: task.AbsolutePaths}
	if task.Encrypt {
		spec.Password = task.Password
	}
	markFail := func(e Entry, err error) {
		if err == nil {
			return
		}
		failed[e.Rel] = true
		if errors.Is(err, context.Canceled) {
			return
		}
		rc.fail("%s: %v", e.Real, err)
	}

	switch task.Compression {
	case "", "ninguna":
		where := describeLocation(Location{Kind: dest.Kind, Host: dest.Host, User: dest.User, Path: base})
		var skip map[string]bool
		plan := &destPlan{}
		if !task.Separated && fsys.Kind() == "local" {
			// Primero se mira todo, sin tocar nada.
			rc.prog.Set("Comparando con " + where)
			if plan, err = rc.planDest(fsys, root, di, selected, all, tops, nil); err != nil {
				return nil, err
			}
			if err := rc.checkGuard(plan, where); err != nil {
				return nil, err
			}
			skip = rc.checkSpace(fsys, root, where, plan.Need, task.RestorePoints)
		} else if err := rc.spaceForAll(fsys, root, where, sizeOf(selected)); err != nil {
			return nil, err
		}
		if err := fsys.MkdirAll(root); err != nil {
			return nil, err
		}
		for _, e := range selected {
			if rc.ctx.Err() != nil {
				return nil, rc.ctx.Err()
			}
			if plan.same[e.Rel] || skip[e.Rel] {
				if skip[e.Rel] {
					failed[e.Rel] = true
					rc.log.Detail("No entró en el destino: %s", e.Rel)
				}
				rc.prog.addBytes(e.Size)
				rc.prog.FileDone()
				continue
			}
			target := fsys.Join(root, e.Rel)
			if e.Dir {
				_ = fsys.MkdirAll(target)
				continue
			}
			rc.prog.SetCurrent(e.Real)
			info := entryInfo(e)
			if task.Encrypt && task.Password != "" {
				markFail(e, rc.copyEncrypted(fsys, e.Abs, target+".rsg", info))
			} else {
				if !task.Separated {
					// Igual tamaño y fecha (con 2 s de tolerancia, por discos FAT/exFAT
					// y copias hechas por otros programas): no hace falta copiarlo.
					if dst, err := fsys.Stat(target); err == nil && dst.Size() == e.Size && absDur(dst.ModTime().Sub(e.MTime)) <= 2*time.Second {
						rc.prog.addBytes(e.Size)
						rc.prog.FileDone()
						continue
					}
				}
				undo := func() {}
				if task.RestorePoints && !task.Separated {
					var kerr error
					if undo, kerr = rc.keepRestorePoint(fsys, root, rc.restoreTS, e.Rel, target); kerr != nil {
						markFail(e, kerr)
						rc.prog.FileDone()
						continue
					}
				}
				err := rc.copier.CopyFile(fsys, e.Abs, target, info, false)
				if err != nil {
					undo()
				}
				if errors.Is(err, errChangedDuringCopy) {
					rc.log.Warn("%s cambió durante la copia; se copió igual (se volverá a copiar la próxima vez)", e.Real)
					failed[e.Rel] = true
					err = nil
				}
				markFail(e, err)
			}
			if rc.settings.LogIndividualFiles {
				rc.log.Detail("Copiado %s", e.Rel)
			}
			rc.prog.FileDone()
		}
		if task.Mirror && !task.Separated && rc.ctx.Err() == nil {
			if len(skip) > 0 {
				// Lo que se quitaría puede ser la única copia de algo que se movió y no entró.
				rc.log.Warn("Espejo: como no entró todo, esta vez no se quita nada del destino")
			} else {
				rc.mirrorClean(fsys, root, all, dirs, tops, di)
			}
		}
		if task.RestorePoints && !task.Separated {
			rc.pruneRestorePoints(fsys, root)
		}
		return []Output{{Dest: di, Path: root, Kind: "carpeta", Only: only}}, nil

	case "individual":
		for _, e := range selected {
			if rc.ctx.Err() != nil {
				return nil, rc.ctx.Err()
			}
			if e.Dir {
				continue
			}
			target := fsys.Join(root, e.Rel) + ext
			info := entryInfo(e)
			var err error
			if task.Format == "7z" {
				dir := filepath.Dir(e.Abs)
				_, err = rc.copier.Write7z(fsys, target, map[string][]string{dir: {filepath.Base(e.Abs)}}, e.Size, spec, tempDir(rc.settings))
				rc.prog.FileDone()
			} else {
				_, err = rc.copier.WriteZip(fsys, target, []ArchiveItem{{Abs: e.Abs, Name: filepath.Base(e.Rel), Info: info}}, spec, nil)
			}
			markFail(e, err)
		}
		return []Output{{Dest: di, Path: root, Kind: "individual", Only: only}}, nil

	case "separado", "global":
		groups := map[int][]Entry{}
		for _, e := range selected {
			k := 0
			if task.Compression == "separado" {
				k = e.Src
			}
			groups[k] = append(groups[k], e)
		}
		keys := make([]int, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		var outs []Output
		for _, k := range keys {
			list := groups[k]
			archName := name
			if task.Compression == "separado" && len(list) > 0 {
				top := strings.SplitN(list[0].Rel, "/", 2)[0]
				archName = name + " - " + sanitizeName(top)
			}
			target := fsys.Join(parent, archName+ext)
			var created []string
			var err error
			if task.Format == "7z" {
				byDir := map[string][]string{}
				var total int64
				for _, e := range list {
					if e.Dir {
						continue
					}
					total += e.Size
					if task.AbsolutePaths {
						byDir[""] = append(byDir[""], e.Abs)
						continue
					}
					// carpeta de trabajo = carpeta padre del origen, así el nombre interno es e.Rel
					srcRoot := strings.SplitN(e.Rel, "/", 2)[0]
					rootAbs := e.Abs
					for i := strings.Count(e.Rel, "/"); i > 0; i-- {
						rootAbs = filepath.Dir(rootAbs)
					}
					parentDir := filepath.Dir(rootAbs)
					if filepath.Base(rootAbs) != srcRoot {
						// nombre renombrado (duplicado): se usa la carpeta del origen
						parentDir = rootAbs
						byDir[parentDir] = append(byDir[parentDir], filepath.FromSlash(strings.SplitN(e.Rel, "/", 2)[len(strings.SplitN(e.Rel, "/", 2))-1]))
						continue
					}
					byDir[parentDir] = append(byDir[parentDir], filepath.FromSlash(e.Rel))
				}
				created, err = rc.copier.Write7z(fsys, target, byDir, total, spec, tempDir(rc.settings))
				for _, e := range list {
					if !e.Dir {
						rc.prog.FileDone()
						if err != nil {
							failed[e.Rel] = true
						}
					}
				}
			} else {
				items := make([]ArchiveItem, 0, len(list))
				for _, e := range list {
					items = append(items, ArchiveItem{Abs: e.Abs, Name: e.Rel, Info: entryInfo(e), Dir: e.Dir})
				}
				created, err = rc.copier.WriteZip(fsys, target, items, spec, func(it ArchiveItem, ferr error) {
					if ferr != nil {
						e := all[it.Name]
						e.Real = it.Abs
						e.Rel = it.Name
						markFail(e, ferr)
					}
				})
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return outs, err
				}
				rc.fail("No se pudo crear %s: %v", target, err)
				for _, e := range list {
					failed[e.Rel] = true
				}
				continue
			}
			if rc.settings.TestArchives && fsys.Kind() == "local" && len(created) > 0 {
				rc.prog.Set("Probando el archivo creado")
				var terr error
				if task.Format == "7z" {
					terr = Test7z(rc.ctx, created[0], spec.Password)
				} else {
					terr = TestZip(created[0], spec.Password)
				}
				if terr != nil {
					rc.fail("La prueba de %s falló: %v", created[0], terr)
				} else {
					rc.log.Info("Archivo verificado: %s", filepath.Base(created[0]))
				}
			}
			kind := "zip"
			if task.Format == "7z" {
				kind = "7z"
			}
			outs = append(outs, Output{Dest: di, Path: created[0], Kind: kind})
		}
		return outs, nil
	}
	return nil, fmt.Errorf("modo de compresión desconocido: %s", task.Compression)
}

type entryFileInfo struct{ e Entry }

func (i entryFileInfo) Name() string       { return filepath.Base(i.e.Real) }
func (i entryFileInfo) Size() int64        { return i.e.Size }
func (i entryFileInfo) Mode() fs.FileMode  { return i.e.Mode }
func (i entryFileInfo) ModTime() time.Time { return i.e.MTime }
func (i entryFileInfo) IsDir() bool        { return i.e.Dir }
func (i entryFileInfo) Sys() any           { return nil }

func entryInfo(e Entry) fs.FileInfo { return entryFileInfo{e} }

func (rc *RunCtx) copyEncrypted(fsys FS, src, target string, info fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := fsys.MkdirAll(fsys.Dir(target)); err != nil {
		return err
	}
	tmp := target + ".rsgtmp"
	w, err := fsys.Create(tmp)
	if err != nil {
		return err
	}
	ew, err := newRSGWriter(w, rc.task.Password)
	if err != nil {
		w.Close()
		return err
	}
	_, cerr := rc.copier.Stream(ew, in, nil)
	if cerr == nil {
		cerr = ew.Close()
	}
	if err := w.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		_ = fsys.Remove(tmp)
		return cerr
	}
	if fsys.Kind() == "ftp" {
		_ = fsys.Remove(target)
	}
	if err := fsys.Rename(tmp, target); err != nil {
		_ = fsys.Remove(target)
		if err := fsys.Rename(tmp, target); err != nil {
			return err
		}
	}
	_ = fsys.Chtimes(target, info.ModTime())
	return nil
}

// mirrorClean borra (o aparta) del destino lo que ya no existe en el origen.
// Sólo trabaja dentro de las carpetas de origen que existen ahora (tops): lo
// que está suelto en el destino, y la copia de un origen que no se encontró
// (un disco desconectado, por ejemplo), no se toca nunca.
func (rc *RunCtx) mirrorClean(fsys FS, root string, all map[string]Entry, dirs, tops map[string]bool, di int) {
	rc.prog.Set("Espejo: limpiando archivos borrados en el origen")
	if len(rc.unreadable) > 0 {
		rc.log.Warn("Espejo: hay carpetas del origen que no se pudieron leer; su copia no se toca")
	}
	all, tops = foldKeys(all), foldKeys(tops)
	keepDirs := map[string]bool{}
	for d := range dirs {
		keepDirs[relKey(d)] = true // también las carpetas vacías que siguen en el origen
	}
	for rel := range all { // (ya normalizado con foldKeys)
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			keepDirs[strings.Join(parts[:i], "/")] = true
		}
	}
	safeRoot := ""
	if rc.settings.SafeMirror {
		if rc.settings.SafeMirrorDir != "" && fsys.Kind() == "local" {
			safeRoot = filepath.Join(rc.settings.SafeMirrorDir, sanitizeName(rc.task.Name), snapName(time.Now()))
		} else {
			holder := fsys.Dir(root)
			if isDirect(rc.task) {
				holder = root
			}
			safeRoot = fsys.Join(holder, "_Espejo seguro ("+sanitizeName(rc.task.Name)+")", snapName(time.Now()))
		}
	}
	removed := 0
	managed := map[string]bool{}
	sourceOK := false
	if isContentsOnly(rc.task) {
		managed = rc.managedTops(di)
		sourceOK = rc.sourceReadable()
	}
	var walk func(dir, rel string)
	walk = func(dir, rel string) {
		entries, err := fsys.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			r := e.Name()
			if rel != "" {
				r = rel + "/" + e.Name()
			}
			p := fsys.Join(dir, e.Name())
			k := relKey(r)
			if underAny(r, rc.unreadable) || (rel == "" && isReservedTop(e.Name())) {
				continue
			}
			if rel == "" {
				if isDir, ok := tops[k]; ok {
					if isDir && e.IsDir() {
						walk(p, r)
					}
					continue
				}
				// Primer nivel que ya no está en el origen: sólo se quita si lo
				// había copiado Resguardo y el origen se pudo leer.
				if !managed[strings.ToLower(r)] || !sourceOK {
					continue
				}
			} else if e.IsDir() {
				if keepDirs[k] {
					walk(p, r)
					continue
				}
				if _, isFile := all[k]; isFile {
					continue
				}
			} else {
				name := e.Name()
				if strings.HasSuffix(name, ".rsg") {
					if _, ok := all[strings.TrimSuffix(k, ".rsg")]; ok {
						continue
					}
				}
				if _, ok := all[k]; ok {
					continue
				}
			}
			if mirrorFilteredOut(rc.filter, rc.srcRoot, rc.topReal, r, e) {
				continue // lo excluyen los filtros: no se copia, pero tampoco se borra del destino
			}
			removed++
			if rc.task.RestorePoints && !rc.task.Separated && rc.restoreTS != "" {
				if _, err := rc.keepRestorePoint(fsys, root, rc.restoreTS, r, p); err != nil {
					rc.log.Warn("Espejo: %s: %v", r, err)
					continue
				}
				rc.log.Detail("Espejo: guardado en puntos de restauración %s", r)
				continue
			}
			if safeRoot != "" {
				target := fsys.Join(safeRoot, r)
				_ = fsys.MkdirAll(fsys.Dir(target))
				if err := fsys.Rename(p, target); err != nil {
					rc.log.Warn("Espejo: no se pudo apartar %s: %v", p, err)
				} else {
					rc.log.Detail("Espejo: apartado %s", r)
				}
			} else {
				if err := fsys.RemoveAll(p); err != nil {
					rc.log.Warn("Espejo: no se pudo borrar %s: %v", p, err)
				} else {
					rc.log.Detail("Espejo: borrado %s", r)
				}
			}
		}
	}
	walk(root, "")
	if removed > 0 {
		if rc.task.RestorePoints && !rc.task.Separated && rc.restoreTS != "" {
			rc.log.Info("Espejo: %d %s en el origen; su copia quedó en %s", removed, plural(removed, "elemento borrado", "elementos borrados"), fsys.Join(root, restorePointsDir, rc.restoreTS))
		} else if safeRoot != "" {
			rc.log.Info("Espejo: %d elementos borrados en el origen se apartaron en %s", removed, safeRoot)
		} else {
			rc.log.Info("Espejo: se borraron %d elementos que ya no estaban en el origen", removed)
		}
	}
}

// applyRetention borra los respaldos más viejos según "copias completas a conservar".
func (rc *RunCtx) applyRetention() {
	task := rc.task
	h := rc.store.History(task.ID)
	var toDelete []BackupRecord
	if task.FullCopiesToKeep > 0 {
		var fulls []BackupRecord
		for _, r := range h {
			if r.Type == TypeFull && r.Project == "" {
				fulls = append(fulls, r)
			}
		}
		if len(fulls) > task.FullCopiesToKeep {
			old := fulls[:len(fulls)-task.FullCopiesToKeep]
			for _, f := range old {
				if f.Parked {
					continue
				}
				toDelete = append(toDelete, f)
				for _, r := range h {
					if r.Parent == f.ID && !r.Parked {
						toDelete = append(toDelete, r)
					}
				}
			}
		}
	}
	if task.DiffCopiesToKeep > 0 {
		var diffs []BackupRecord
		for _, r := range h {
			if r.Type == TypeDiff {
				diffs = append(diffs, r)
			}
		}
		if len(diffs) > task.DiffCopiesToKeep {
			for _, d := range diffs[:len(diffs)-task.DiffCopiesToKeep] {
				if !d.Parked {
					toDelete = append(toDelete, d)
				}
			}
		}
	}
	if len(toDelete) == 0 {
		return
	}
	ids := map[string]bool{}
	for _, r := range toDelete {
		if ids[r.ID] {
			continue
		}
		ids[r.ID] = true
		rc.log.Info("Se borra el respaldo viejo del %s (%s)", r.Started.Format("02/01/2006 15:04"), typeLabel(r.Type))
		deleteRecordFiles(rc.task, r, rc.settings, rc.log)
	}
	_ = rc.store.UpdateRecords(task.ID, func(h []BackupRecord) []BackupRecord {
		out := h[:0]
		for _, r := range h {
			if !ids[r.ID] {
				out = append(out, r)
			}
		}
		return out
	})
}

func deleteRecordFiles(task Task, r BackupRecord, settings Settings, log *Logger) {
	for _, o := range r.Outputs {
		if o.Dest >= len(task.Destinations) {
			continue
		}
		fsys, _, err := openFS(task.Destinations[o.Dest], settings)
		if err != nil {
			log.Warn("No se pudo abrir el destino para borrar %s: %v", o.Path, err)
			continue
		}
		paths := []string{o.Path}
		if len(o.Only) > 0 {
			// Modo directo: el destino es compartido; sólo se borra lo de esta tarea.
			paths = nil
			for _, top := range o.Only {
				if !safeTopName(top) {
					continue
				}
				for _, suf := range []string{"", ".rsg", ".zip", ".7z"} {
					if p := fsys.Join(o.Path, top+suf); existsFS(fsys, p) {
						paths = append(paths, p)
					}
				}
			}
		} else if strings.HasSuffix(o.Path, ".001") {
			base := strings.TrimSuffix(o.Path, ".001")
			for i := 2; i < 1000; i++ {
				p := fmt.Sprintf("%s.%03d", base, i)
				if !existsFS(fsys, p) {
					break
				}
				paths = append(paths, p)
			}
		}
		for _, p := range paths {
			if err := fsys.RemoveAll(p); err != nil {
				log.Warn("No se pudo borrar %s: %v", p, err)
			}
		}
		fsys.Close()
	}
}

// downloadRemote baja un origen FTP/SFTP completo a una carpeta temporal.
func downloadRemote(rc *RunCtx, loc Location, tmpRoot string, filter *Filter) (string, error) {
	fsys, base, err := openFS(loc, rc.settings)
	if err != nil {
		return "", err
	}
	defer fsys.Close()
	work, err := os.MkdirTemp(tmpRoot, "origen-")
	if err != nil {
		return "", err
	}
	name := sanitizeName(filepath.Base(strings.TrimRight(strings.ReplaceAll(base, "\\", "/"), "/")))
	if name == "_" || name == "" {
		name = sanitizeName(loc.Host)
	}
	local := filepath.Join(work, name)
	st, err := fsys.Stat(base)
	if err != nil {
		return "", err
	}
	get := func(rp, lp string, info fs.FileInfo) error {
		r, err := fsys.Open(rp)
		if err != nil {
			return err
		}
		defer r.Close()
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
			return err
		}
		w, err := os.Create(lp)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		w.Close()
		if err == nil && !info.ModTime().IsZero() {
			_ = os.Chtimes(lp, info.ModTime(), info.ModTime())
		}
		return err
	}
	if !st.IsDir() {
		return local, get(base, local, st)
	}
	var walk func(rp, lp string) error
	walk = func(rp, lp string) error {
		if rc.ctx.Err() != nil {
			return rc.ctx.Err()
		}
		if err := os.MkdirAll(lp, 0o755); err != nil {
			return err
		}
		entries, err := fsys.ReadDir(rp)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if filter != nil && !filter.Allowed(e.Name(), e, "") {
				continue
			}
			if e.IsDir() {
				if rc.task.IncludeSubdirs {
					if err := walk(fsys.Join(rp, e.Name()), filepath.Join(lp, e.Name())); err != nil {
						return err
					}
				}
				continue
			}
			rc.prog.SetCurrent(fsys.Join(rp, e.Name()))
			if err := get(fsys.Join(rp, e.Name()), filepath.Join(lp, e.Name()), e); err != nil {
				rc.fail("No se pudo bajar %s: %v", fsys.Join(rp, e.Name()), err)
			}
		}
		return nil
	}
	return local, walk(base, local)
}

func tempDir(s Settings) string {
	if s.TempDir != "" {
		if err := os.MkdirAll(s.TempDir, 0o755); err == nil {
			return s.TempDir
		}
	}
	d := filepath.Join(dataDir(), "tmp")
	_ = os.MkdirAll(d, 0o755)
	return d
}

func humanBytes(b int64) string {
	const u = 1024
	if b < u {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(u), 0
	for n := b / u; n >= u; n /= u {
		div *= u
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// Puntos de restauración de las copias que se actualizan en el lugar.
const restorePointsDir = "_Resguardo versiones"
const restorePointsKeep = 5

// keepRestorePoint aparta la versión que está en el destino antes de pisarla.
// Si no se pudo guardar devuelve un error: quien llama NO tiene que pisarla.
// undo la vuelve a su lugar (si después falla la copia).
func (rc *RunCtx) keepRestorePoint(fsys FS, root, ts, rel, target string) (undo func(), err error) {
	undo = func() {}
	if _, err := fsys.Stat(target); err != nil {
		return undo, nil // no había nada que guardar
	}
	parts := append([]string{root, restorePointsDir, ts}, strings.Split(rel, "/")...)
	dst := fsys.Join(parts...)
	if err := fsys.MkdirAll(fsys.Dir(dst)); err != nil {
		return undo, fmt.Errorf("no se tocó, porque no se pudo guardar su versión anterior: %w", err)
	}
	if err := fsys.Rename(target, dst); err != nil {
		return undo, fmt.Errorf("no se tocó, porque no se pudo guardar su versión anterior: %w", err)
	}
	return func() {
		if _, err := fsys.Stat(target); err == nil {
			return // la copia nueva llegó a quedar
		}
		if err := fsys.Rename(dst, target); err != nil {
			rc.log.Warn("%s: la copia falló y la versión anterior quedó en %s", rel, dst)
		}
	}, nil
}

// pruneRestorePoints deja sólo los últimos puntos de restauración.
func (rc *RunCtx) pruneRestorePoints(fsys FS, root string) {
	dir := fsys.Join(root, restorePointsDir)
	ents, err := fsys.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		// Sólo las carpetas con fecha: en la misma carpeta pueden estar las
		// versiones de las tareas de Proyectos de DAW, que tienen su propia limpieza.
		if _, ok := parseSnap(e.Name()); ok && e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // los nombres son fechas: el orden alfabético es el cronológico
	for len(names) > restorePointsKeep {
		if err := fsys.RemoveAll(fsys.Join(dir, names[0])); err != nil {
			rc.log.Warn("No se pudo borrar el punto de restauración %s: %v", names[0], err)
		} else {
			rc.log.Info("Se borró el punto de restauración más viejo (%s)", names[0])
		}
		names = names[1:]
	}
}

// mirrorFilteredOut: lo que hay en el destino y los filtros de la tarea excluyen
// (por ejemplo "Saltear cachés de DAW" con los Thumbs.db, o una carpeta
// excluida) no lo toca el espejo: no se respalda, pero tampoco se borra.
func mirrorFilteredOut(f *Filter, srcRoot string, topReal map[string]string, rel string, info fs.FileInfo) bool {
	name := strings.TrimSuffix(info.Name(), ".rsg")
	if (!info.IsDir() && isNeverCopyFile(name)) || (info.IsDir() && isNeverCopyDir(name)) {
		return true
	}
	if f == nil {
		return false
	}
	src := ""
	if srcRoot != "" {
		src = filepath.Join(srcRoot, filepath.FromSlash(rel))
	} else {
		top, rest, _ := strings.Cut(rel, "/")
		if base, ok := topReal[top]; ok {
			src = filepath.Join(base, filepath.FromSlash(rest))
		}
	}
	if src == "" {
		return false
	}
	return !f.Allowed(src, renamedInfo{info, name}, filepath.Base(filepath.Dir(src)))
}

// renamedInfo es un FileInfo con otro nombre (sin ".rsg").
type renamedInfo struct {
	fs.FileInfo
	name string
}

func (r renamedInfo) Name() string { return r.name }

func foldKeys[V any](m map[string]V) map[string]V {
	if !foldRel {
		return m
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[relKey(k)] = v
	}
	return out
}

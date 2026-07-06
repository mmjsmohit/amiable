package agent

func (r *Registry) registerAll() {
	r.registerReadFile()
	r.registerWriteFile()
	r.registerUpdateFile()
	r.registerDeleteFile()
	r.registerListFiles()
	r.registerRunCommand()
}

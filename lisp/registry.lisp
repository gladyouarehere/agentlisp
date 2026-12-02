(in-package #:agentlisp)

;;; METADATA is a published, immutable JSON object. A reader needing only
;;; id/name/pid (ping) can take one pointer without waiting for sidecar I/O.
;;; Never hand its strings, vectors or tables to callers of the public API.
(defstruct (server (:constructor %make-server) (:copier nil))
  metadata meta-path socket-path
  (started-tick (get-internal-real-time))
  dispatch serialize-mutex (max-output-bytes 262144) (max-connections 16)
  (log-buffer (make-log-ring-buffer)) test-fn reload-fn capture-output-p
  (actions (make-hash-table :test 'equal)) ; name -> (function . description)
  (lock (sb-thread:make-mutex :name "agentlisp server"))
  (meta-lock (sb-thread:make-mutex :name "agentlisp metadata writer"))
  (capacity (sb-thread:make-waitqueue :name "agentlisp connection capacity"))
  listener acceptor workers (next-connection 0)
  socket-owned-p metadata-owned-p capture-installed-p stop-requested-p exit-requested-p
  cleaned-p cleanup-error)

(defun server-stopping-p (s)
  (sb-thread:with-mutex ((server-lock s)) (server-stop-requested-p s)))

(defun server-uptime (s)
  (floor (- (get-internal-real-time) (server-started-tick s)) internal-time-units-per-second))

(defun copy-wire-value (value)
  (typecase value
    (string (copy-seq value))
    (vector (map 'simple-vector #'copy-wire-value value))
    (hash-table (let ((out (json-object)))
                  (maphash (lambda (k v) (setf (gethash (copy-seq k) out) (copy-wire-value v))) value)
                  out))
    (t value)))

(defun server-meta-snapshot (s)
  (copy-wire-value (server-metadata s)))

(defun server-action (s name)
  (sb-thread:with-mutex ((server-lock s)) (car (gethash name (server-actions s)))))

(defun server-put-action (s name fn description)
  (unless (and (stringp name) (plusp (length name)) (stringp description))
    (rpc-fail "INVALID_PARAMS" "Expected action name and description strings"))
  (let ((fn (coerce fn 'function)))
    (sb-thread:with-mutex ((server-lock s))
      (when (server-stop-requested-p s) (rpc-fail "SHUTTING_DOWN" "Server is stopping"))
      (setf (gethash (copy-seq name) (server-actions s)) (cons fn (copy-seq description))))
    fn))

(defun server-info (s)
  (multiple-value-bind (meta actions)
      (sb-thread:with-mutex ((server-lock s))
        (values (server-metadata s)
                (loop for name being the hash-keys of (server-actions s) using (hash-value entry)
                      collect (json-object "name" (copy-seq name) "description" (copy-seq (cdr entry))))))
    (let ((info (copy-wire-value meta)))
      (setf (gethash "uptime_sec" info) (server-uptime s)
            (gethash "systems" info) (map 'simple-vector #'copy-seq
                                          (sort (copy-list (asdf:already-loaded-systems)) #'string<))
            (gethash "packages_count" info) (length (list-all-packages))
            (gethash "threads_count" info) (length (sb-thread:list-all-threads))
            (gethash "capabilities" info) (copy-wire-value
              #("ping" "info" "eval" "load_file" "compile_file" "reload_system" "test" "introspect"
                "logs" "action" "update_meta" "shutdown"))
            (gethash "actions" info) (coerce (sort actions #'string< :key (lambda (a) (gethash "name" a))) 'vector)
            (gethash "has_test_fn" info) (json-bool (server-test-fn s))
            (gethash "has_reload_fn" info) (json-bool (server-reload-fn s))
            (gethash "capture_output" info) (json-bool (server-capture-output-p s))
            (gethash "serialize" info) (json-bool (server-serialize-mutex s)))
      info)))

;;; Native paths stay literal: e.g. [test] and backslashes in AGENTLISP_DIR
;;; are OS filename characters, not Common Lisp pathname patterns/escapes.
(defun native-path-string (path)
  (etypecase path (string path) (pathname (sb-ext:native-namestring path))))

(defun child-path (dir name)
  (concatenate 'string dir (if (string= dir "/") "" "/") name))

(defun absolute-directory-name (dir)
  (let* ((raw (native-path-string dir))
         (abs (if (and (plusp (length raw)) (char= #\/ (char raw 0))) raw
                  (child-path (sb-posix:getcwd) raw)))
         (parts nil))
    (when (find (code-char 0) raw) (error 'agentlisp-error :message "NUL in directory name"))
    ;; Lexical normalization matches Go's filepath.Abs/Clean and does not
    ;; follow the final directory entry (which must be checked with lstat).
    (dolist (part (uiop:split-string abs :separator "/"))
      (cond ((or (zerop (length part)) (string= part ".")))
            ((string= part "..") (pop parts)) (t (push part parts))))
    (format nil "/~{~A~^/~}" (nreverse parts))))

(defun runtime-directory-name (&optional override)
  (flet ((env (k) (let ((v (sb-ext:posix-getenv k))) (and v (plusp (length v)) v))))
    (absolute-directory-name
     (or override (env "AGENTLISP_DIR")
         (let ((xdg (env "XDG_RUNTIME_DIR"))) (when xdg (child-path xdg "agentlisp")))
         (format nil "/tmp/agentlisp-~D" (sb-posix:geteuid))))))

(defun lstat-if-present (path)
  (handler-case (sb-posix:lstat path)
    (sb-posix:syscall-error (e) (unless (= (sb-posix:syscall-errno e) sb-posix:enoent) (error e)))))

(defun ensure-runtime-dir (dir)
  ;; mkdir takes the private mode *at creation*. Never chmod an existing
  ;; directory to make an unsafe or symlinked destination appear safe.
  (let ((path "/"))
    (dolist (part (uiop:split-string dir :separator "/"))
      (unless (zerop (length part))
        (setf path (child-path path part))
        (handler-case (progn (sb-posix:mkdir path #o700) (sb-posix:chmod path #o700))
          (sb-posix:syscall-error (e) (unless (= (sb-posix:syscall-errno e) sb-posix:eexist) (error e)))))))
  (let* ((st (sb-posix:lstat dir)) (mode (sb-posix:stat-mode st)))
    (unless (and (sb-posix:s-isdir mode) (= (sb-posix:stat-uid st) (sb-posix:geteuid))
                 (zerop (logand #o077 mode)))
      (error 'agentlisp-error :message (format nil "Unsafe runtime directory ~S: expected a private directory owned by uid ~D" dir (sb-posix:geteuid)))))
  dir)

(defun registry-slug (name)
  (let ((slug (string-trim "-"
                (with-output-to-string (out)
                  (loop with invalid = nil for c across name do
                    (cond ((or (char<= #\a c #\z) (char<= #\A c #\Z) (char<= #\0 c #\9)
                               (char= c #\_) (char= c #\-))
                           (write-char (char-downcase c) out) (setf invalid nil))
                          ((not invalid) (write-char #\- out) (setf invalid t))))))))
    (if (zerop (length slug)) "lisp" (subseq slug 0 (min 32 (length slug))))))

(defun fnv-name-hash (name)
  (let ((hash #x811c9dc5))
    (loop for byte across (sb-ext:string-to-octets name :external-format :utf-8)
          do (setf hash (ldb (byte 32 0) (* #x01000193 (logxor byte hash)))))
    (string-downcase (format nil "~8,'0X" hash))))

(defun registry-paths (dir name pid)
  (let* ((slug (registry-slug name)) (suffix (format nil "-~D.sock" pid))
         (room (- 104 (length (sb-ext:string-to-octets (child-path dir suffix) :external-format :utf-8)))))
    (when (> (length slug) room)
      (setf slug (if (>= room 4) (subseq slug 0 room) (fnv-name-hash name))))
    (when (> (length slug) room)
      (error 'agentlisp-error :message (format nil "UNIX_PATH_MAX exceeded under ~S; choose a shorter private socket directory" dir)))
    (let ((id (format nil "~A-~D" slug pid)))
      (values id (child-path dir (concatenate 'string id ".sock"))
              (child-path dir (concatenate 'string id ".json"))))))

(defun detect-project-root (cwd)
  (loop for dir = cwd then (if (zerop (position #\/ dir :from-end t)) "/"
                               (subseq dir 0 (position #\/ dir :from-end t)))
        for path = (sb-ext:parse-native-namestring dir nil #P"/" :as-directory t)
        when (or (ignore-errors (sb-posix:stat (child-path dir ".git")))
                 (ignore-errors (uiop:directory-files path "*.asd"))) return dir
        when (string= dir "/") return cwd))

(defun meta-text (value)
  (cond ((null value) "") ((stringp value) (copy-seq value))
        (t (rpc-fail "INVALID_PARAMS" "Expected metadata string"))))

(defun meta-tags (value)
  (unless (and (typep value 'sequence) (not (stringp value)) (every #'stringp value))
    (rpc-fail "INVALID_PARAMS" "tags must be a sequence of strings"))
  (map 'simple-vector #'copy-seq value))

(defun make-server-metadata (id socket name description project-root hints tags dispatch)
  (json-object "v" *protocol-version* "id" id "name" (copy-seq name) "pid" (sb-posix:getpid)
               "started_at" (format-rfc3339-utc) "cwd" (sb-posix:getcwd)
               "project_root" (meta-text (and project-root (native-path-string project-root)))
               "description" (meta-text description) "hints" (meta-text hints) "tags" (meta-tags tags)
               "socket" socket "lisp" (json-object "impl" (lisp-implementation-type)
                                                  "version" (lisp-implementation-version) "arch" (machine-type))
               "has_dispatch" (json-bool dispatch)))

(defun unlink-if-present (path)
  (handler-case (sb-posix:unlink path)
    (sb-posix:syscall-error (e) (unless (= (sb-posix:syscall-errno e) sb-posix:enoent) (error e)))))

(defun cleanup-registry-files (sock-path meta-path)
  ;; Only pass pathnames actually acquired by this generation. If bind failed,
  ;; BOTH paths may belong to somebody else (including a perfectly live server).
  (unwind-protect (when meta-path (unlink-if-present meta-path))
    (when sock-path (unlink-if-present sock-path))))

(defun write-metadata-atomic (path meta &optional after-publish)
  (let ((tmp (concatenate 'string path ".tmp")) fd stream created)
    (sb-sys:without-interrupts
      (unwind-protect
           (progn
             ;; O_EXCL does not follow a pre-existing tmp file, even a symlink.
             (setf fd (sb-posix:open tmp (logior sb-posix:o-wronly sb-posix:o-creat sb-posix:o-excl) #o600)
                   created t)
             (sb-posix:fchmod fd #o600)
             (setf stream (sb-sys:make-fd-stream fd :output t :element-type 'character
                                                 :external-format :utf-8 :auto-close t))
             (sb-sys:with-local-interrupts
               (json-encode-to-stream meta stream)
               (finish-output stream))
             (when (> (sb-posix:stat-size (sb-posix:fstat fd)) +json-max-bytes+)
               (rpc-fail "INVALID_PARAMS" "Metadata exceeds the 4 MiB limit"))
             (close stream) (setf stream nil fd nil)
             (sb-posix:rename tmp path) (setf created nil)
             (when after-publish (funcall after-publish)))
        (cond (stream (close stream :abort t)) (fd (sb-posix:close fd)))
        (when created (unlink-if-present tmp)))))
  meta)

(defun server-update-meta (s &key (description nil description-p) (hints nil hints-p)
                                  (tags nil tags-p) (project-root nil root-p))
  (sb-thread:with-mutex ((server-meta-lock s))
    (when (server-stopping-p s) (rpc-fail "SHUTTING_DOWN" "Server is stopping"))
    (let ((meta (server-meta-snapshot s)))
      (when description-p (setf (gethash "description" meta) (meta-text description)))
      (when hints-p (setf (gethash "hints" meta) (meta-text hints)))
      (when tags-p (setf (gethash "tags" meta) (meta-tags tags)))
      (when root-p (setf (gethash "project_root" meta) (meta-text (and project-root (native-path-string project-root)))))
      ;; Commit to memory only after committing to disk. Readers see either the
      ;; complete prior snapshot or the complete update, even on a failed write.
      (write-metadata-atomic (server-meta-path s) meta (lambda () (setf (server-metadata s) meta)))
      (copy-wire-value meta))))

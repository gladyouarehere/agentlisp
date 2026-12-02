(in-package #:agentlisp)

(defun introspection-package (name)
  (unless (stringp name) (rpc-fail "INVALID_PARAMS" "package must be a string"))
  (or (find-package name) (find-package (string-upcase name))
      (rpc-fail "UNKNOWN_PACKAGE" "Unknown package: ~A" name)))

(defun symbol-package-name (symbol)
  (let ((home (symbol-package symbol)))
    (if home (package-name home) "")))

(defun symbol-exported-p (symbol)
  (let ((home (symbol-package symbol)))
    (and home (eq :external (nth-value 1 (find-symbol (symbol-name symbol) home))))))

(defun qualified-symbol-name (symbol)
  (let ((home (symbol-package symbol)))
    (if home
        (concatenate 'string (package-name home) (if (symbol-exported-p symbol) ":" "::") (symbol-name symbol))
        (concatenate 'string "#:" (symbol-name symbol)))))

(defun resolve-symbol-designator (designator default-package)
  "Look up a name, never READ or INTERN it. Even CL:NIL is a successful find."
  (unless (and (stringp designator) (plusp (length designator)))
    (rpc-fail "INVALID_PARAMS" "symbol must be a non-empty string"))
  (let* ((colon (position #\: designator))
         (double (and colon (eql (position #\: designator :start (1+ colon)) (1+ colon))))
         (start (if colon (+ colon (if double 2 1)) 0)))
    (when (or (= start (length designator)) (position #\: designator :start start)
              (and double (zerop colon)))
      (rpc-fail "INVALID_PARAMS" "Malformed symbol designator: ~A" designator))
    (let* ((package (introspection-package (cond ((not colon) default-package)
                                                 ((zerop colon) "KEYWORD")
                                                 (t (subseq designator 0 colon)))))
           (name (subseq designator start)))
      (multiple-value-bind (symbol status) (find-symbol name package)
        (unless status (setf (values symbol status) (find-symbol (string-upcase name) package)))
        (unless (and status (or (not colon) double (eq status :external)))
          (rpc-fail "SYMBOL_NOT_FOUND" "Symbol not found: ~A" designator))
        (values symbol (symbol-package symbol) (symbol-exported-p symbol))))))

;;; SBCL's DEFINITION-SOURCE-CHARACTER-OFFSET is in fact a file position
;;; taken immediately *before* READ-PRESERVING-WHITESPACE (SBCL 2.6.9).
;;; That is a byte offset, often at the end of the preceding top-level form.
;;; Skip reader whitespace/comments without reading/evaluating any source.
(defun source-form-file-position (stream anchor)
  (when (file-position stream anchor)
    (loop for pos = (file-position stream) for c = (read-char stream nil) while c do
      (cond ((member c '(#\Space #\Newline #\Tab #\Return #\Page)))
            ((char= c #\;) (loop for ch = (read-char stream nil) until (or (null ch) (char= ch #\Newline))))
            ((and (char= c #\#) (eql (peek-char nil stream nil) #\|))
             (read-char stream)
             (loop with depth = 1 for ch = (read-char stream nil) while (and ch (plusp depth)) do
               (cond ((and (char= ch #\#) (eql (peek-char nil stream nil) #\|))
                      (read-char stream) (incf depth))
                     ((and (char= ch #\|) (eql (peek-char nil stream nil) #\#))
                      (read-char stream)
                      (when (zerop (decf depth)) (return))))))
            (t (return pos))))))

(defun char-offset-to-line (pathname offset &key sbcl-file-position)
  "Return the 1-based line and character offset, or NIL if unavailable.
With SBCL-FILE-POSITION, resolve the raw compiler offset to the actual form."
  (when (and pathname (typep offset '(integer 0)))
    (handler-case
        (with-open-file (in pathname :external-format sb-ext:*default-source-external-format*
                                     :if-does-not-exist nil)
          (when in
            (let ((target (if sbcl-file-position (source-form-file-position in offset) offset))
                  (line 1) (chars 0) (buffer (make-string 2048)))
              (when target
                (file-position in :start)
                (loop for pos = (if sbcl-file-position (file-position in) chars) while (< pos target) do
                  (let ((n (read-sequence buffer in :end (min (length buffer) (- target pos)))))
                    (when (zerop n) (return-from char-offset-to-line nil))
                    (cond ((and sbcl-file-position (> (file-position in) target))
                           ;; A chunk crossed the target due to multibyte characters.
                           (file-position in pos)
                           (loop while (< (file-position in) target) do
                             (when (char= #\Newline (read-char in)) (incf line)) (incf chars)))
                          (t (incf chars n) (incf line (count #\Newline buffer :end n))))))
                (values line chars)))))
      (error () nil))))

(defun source-entry (key name source)
  (let* ((path (sb-introspect:definition-source-pathname source))
         (file (and path (or (ignore-errors (sb-ext:native-namestring (translate-logical-pathname path)))
                             (namestring path))))
         (offset (sb-introspect:definition-source-character-offset source)))
    (multiple-value-bind (line char-offset) (char-offset-to-line path offset :sbcl-file-position t)
      (json-object key name "file" (or file :null) "line" (or line :null)
                   "char_offset" (or char-offset offset :null)))))

(defun introspection-sources (symbol limit)
  (coerce (loop with remaining = limit
                for type in '(:function :macro :generic-function :variable :constant :class :condition :structure :type)
                while (plusp remaining) append
                (loop for src in (sb-introspect:find-definition-sources-by-name symbol type)
                      while (plusp remaining) do (decf remaining)
                      collect (source-entry "type" (string-downcase (symbol-name type)) src)))
          'vector))

(defun map-introspection-items (function list limit)
  (coerce (loop for item in list repeat limit collect (funcall function item)) 'vector))

(defun intro-print (object &key (limit 16384))
  (let ((*print-circle* t) (*print-readably* nil) (*print-length* 100) (*print-level* 12))
    (guard-output-string (lambda (s) (write object :stream s)) :limit limit)))

(defun symbol-kinds (symbol)
  (coerce (append (cond ((special-operator-p symbol) '("special-operator"))
                        ((macro-function symbol) '("macro"))
                        ((and (fboundp symbol) (typep (fdefinition symbol) 'generic-function))
                         '("function" "generic-function"))
                        ((fboundp symbol) '("function")))
                  (when (or (boundp symbol) (sb-introspect:find-definition-sources-by-name symbol :variable)) '("variable"))
                  (when (find-class symbol nil) '("class"))
                  (when (typep (find-class symbol nil) 'structure-class) '("struct")))
          'vector))

(defun describe-symbol-result (symbol limit)
  (let ((*print-circle* t) (*print-length* 20) (*print-level* 8) (*print-readably* nil)
        (doc (or (documentation symbol 'function) (documentation symbol 'variable) (documentation symbol 'type))))
    (json-object
     "symbol" (qualified-symbol-name symbol) "package" (symbol-package-name symbol)
     "exported" (json-bool (symbol-exported-p symbol)) "kind" (symbol-kinds symbol)
     "arglist" (if (fboundp symbol)
                   (multiple-value-bind (args unknown) (sb-introspect:function-lambda-list symbol)
                     (cond (unknown "") (args (intro-print args)) (t "()"))) "")
     "doc" (if doc (guard-output-string (lambda (s) (write-string doc s))) "")
     "boundp" (json-bool (boundp symbol)) "fboundp" (json-bool (fboundp symbol))
     "value_preview" (if (boundp symbol)
                         (try-guard-report
                          (lambda () (guard-output-string (lambda (s) (write (symbol-value symbol) :stream s)) :limit 4096))
                          "#<unprintable>")
                         :null)
     "describe_text" (try-guard-report
                      (lambda () (guard-output-string (lambda (s) (describe symbol s))))
                      "Describe output unavailable")
     "sources" (introspection-sources symbol limit))))

(defun xref-result (symbol lookup limit)
  (json-object
   "symbol" (qualified-symbol-name symbol)
   "entries" (map-introspection-items
              (lambda (pair)
                (source-entry "caller" (if (symbolp (car pair)) (qualified-symbol-name (car pair)) (intro-print (car pair)))
                              (cdr pair)))
              (when (plusp limit) (funcall lookup symbol)) limit)))

(defun apropos-result (pattern package limit)
  (unless (stringp pattern) (rpc-fail "INVALID_PARAMS" "pattern must be a string"))
  (let ((package (when package (introspection-package package))))
    (flet ((precedes (a b)
             (let ((ap (symbol-package-name a)) (bp (symbol-package-name b)))
               (if (string= ap bp) (string< (symbol-name a) (symbol-name b)) (string< ap bp))))
           (match (symbol)
             (json-object "symbol" (qualified-symbol-name symbol) "package" (symbol-package-name symbol)
                          "exported" (json-bool (symbol-exported-p symbol))
                          "fboundp" (json-bool (fboundp symbol)) "boundp" (json-bool (boundp symbol)))))
      (json-object "pattern" pattern "matches"
                   (map-introspection-items #'match
                                            (when (plusp limit) (stable-sort (apropos-list pattern package) #'precedes))
                                            limit)))))

(defun macroexpand-result (code package once)
  (unless (stringp code) (rpc-fail "INVALID_PARAMS" "code must be a string"))
  (let* ((*package* (introspection-package package))
         (*read-eval* nil)
         (form (handler-case
                   (with-input-from-string (s code)
                     (let ((form (read s nil s)))
                       (when (or (eq form s) (not (eq s (read s nil s))))
                         (error "Expected exactly one Lisp form"))
                       form))
                 (error (c) (rpc-fail "READ_ERROR" "~A" (compiler-message c))))))
    (multiple-value-bind (expanded expanded-p) (funcall (if once #'macroexpand-1 #'macroexpand) form)
      (json-object "expanded" (intro-print expanded) "expanded_p" (json-bool expanded-p)))))

(defun package-row (package)
  (let ((count 0))
    (do-external-symbols (s package) (declare (ignore s)) (incf count))
    (json-object "name" (package-name package) "nicknames" (coerce (sort (copy-list (package-nicknames package)) #'string<) 'vector)
                 "exported_count" count)))

(defun introspect-op (kind &key symbol package (pattern "") code (limit 100))
  (unless (and (stringp kind) (typep limit '(integer 0)))
    (rpc-fail "INVALID_PARAMS" "kind must be a string and limit a non-negative integer"))
  (let ((context (or package "CL-USER")))
    (cond
      ((member kind '("describe" "source" "who_calls" "who_references") :test #'string=)
       (let ((sym (resolve-symbol-designator symbol context)))
         (cond ((string= kind "describe") (describe-symbol-result sym limit))
               ((string= kind "source") (json-object "symbol" (qualified-symbol-name sym) "sources" (introspection-sources sym limit)))
               (t (xref-result sym (if (string= kind "who_calls") #'sb-introspect:who-calls #'sb-introspect:who-references) limit)))))
      ((string= kind "apropos") (apropos-result pattern package limit))
      ((member kind '("macroexpand" "macroexpand_1") :test #'string=)
       (macroexpand-result code context (string= kind "macroexpand_1")))
      ((string= kind "packages")
       (json-object "packages" (map-introspection-items #'package-row (sort (list-all-packages) #'string< :key #'package-name) limit)))
      ((string= kind "systems")
       (json-object "systems" (map-introspection-items #'identity (sort (copy-list (asdf:already-loaded-systems)) #'string<) limit)))
      ((string= kind "threads")
       (json-object "threads" (map-introspection-items
                               (lambda (th) (json-object "name" (or (sb-thread:thread-name th) "")
                                                         "alive" (json-bool (sb-thread:thread-alive-p th))))
                               (sb-thread:list-all-threads) limit)))
      ((string= kind "memory")
       (json-object "dynamic_usage_bytes" (sb-kernel:dynamic-usage)
                    "gc_run_time_ms" (floor (* 1000 sb-ext:*gc-run-time*) internal-time-units-per-second)))
      (t (rpc-fail "INVALID_PARAMS" "Unknown introspection kind: ~A" kind)))))
